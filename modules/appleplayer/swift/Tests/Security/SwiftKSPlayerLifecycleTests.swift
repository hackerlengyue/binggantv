import AVFoundation
import Testing
@testable import KSPlayer

private func replaceMedia(_ player: any MediaPlayerProtocol, with url: URL, options: KSOptions) {
    player.replace(url: url, options: options)
}

@MainActor
@Suite(.mediaFixture)
struct SwiftKSPlayerLifecycleTests {
    @Test func avPlayerInstallsGainForCurrentItemAndRetainsEarlyVolume() async throws {
        let engine = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { engine.shutdown() }
        var notified = false
        engine.onSoftwareGainReady = { notified = true }
        engine.softwareGain = 1.75
        engine.prepareToPlay()
        engine.replace(url: fixture("variants.mp4"), options: KSOptions())
        engine.prepareToPlay()
        try await waitFor("replacement audio mix") { engine.supportsSoftwareGain }
        #expect(engine.player.currentItem?.audioMix?.inputParameters.isEmpty == false)
        #expect(engine.softwareGain == 1.75)
        #expect(notified)
        engine.shutdown()
        #expect(!engine.supportsSoftwareGain)
    }

    @Test func avPlayerDisablingLoopRestoresPauseAtEnd() async throws {
        let options = KSOptions()
        options.isLoopPlay = true
        let engine = KSAVPlayer(url: fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await waitFor("loop item") { engine.player.currentItem != nil }
        engine.setLoopPlay(false)
        #expect(engine.player.actionAtItemEnd == .pause)
    }

    @Test(arguments: [false, true], [false, true])
    func synchronousProtocolReplacementKeepsTheNewAsset(useFFmpeg: Bool, offMain: Bool) async throws {
        let options = KSOptions()
        options.videoDisable = true
        let original = fixture("silent.mp4")
        let replacement = fixture("variants.mp4")
        let player: any MediaPlayerProtocol = useFFmpeg
            ? KSMEPlayer(url: original, options: options)
            : KSAVPlayer(url: original, options: options)
        defer { player.shutdown() }

        if offMain {
            await withCheckedContinuation { continuation in
                DispatchQueue.global().async {
                    replaceMedia(player, with: replacement, options: options)
                    DispatchQueue.main.async { continuation.resume() }
                }
            }
        } else {
            replaceMedia(player, with: replacement, options: options)
        }
        player.prepareToPlay()
        try await waitFor("replacement ready") { player.isReadyToPlay }
        if let avPlayer = player as? KSAVPlayer {
            #expect((avPlayer.player.currentItem?.asset as? AVURLAsset)?.url == replacement)
        } else {
            #expect(!player.tracks(mediaType: .audio).isEmpty)
        }
    }

    @Test(arguments: [false, true])
    func queuedAVItemEOFCannotFinishAfterSeekSettles(seekingAtReceipt: Bool) async throws {
        let options = KSOptions()
        options.isLoopPlay = false
        let engine = KSAVPlayer(url: fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        let probe = FinishProbe()
        engine.delegate = probe
        engine.prepareToPlay()
        try await waitFor("seekable AVPlayerItem") { engine.isReadyToPlay && engine.seekable }
        let item = try #require(engine.player.currentItem)
        engine.pause()

        var result: Bool?
        func startSeek() {
            engine.seek(time: 1, performSeek: { _, complete in
                if seekingAtReceipt {
                    DispatchQueue.main.async { complete(true) }
                } else {
                    complete(true)
                }
            }) { result = $0 }
        }
        // Enqueue seek settlement ahead of EOF delivery. With main blocked,
        // the background receipt still sees either the active or old seek.
        if seekingAtReceipt {
            startSeek()
            #expect(engine.playbackState == .seeking)
        } else {
            DispatchQueue.main.async { startSeek() }
        }
        let posted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            NotificationCenter.default.post(name: .AVPlayerItemDidPlayToEndTime, object: item)
            posted.signal()
        }
        let waitForPost = { posted.wait(timeout: .now() + 5) }
        try #require(waitForPost() == .success)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }

        #expect(result == true)
        #expect(engine.playbackState == .paused)
        #expect(probe.errors.isEmpty)
        NotificationCenter.default.post(name: .AVPlayerItemDidPlayToEndTime, object: item)
        #expect(engine.playbackState == .finished)
        #expect(probe.errors.count == 1)
    }

    @Test(arguments: [false, true])
    func avPlayerIgnoresEOFAfterPlaybackCommandDuringSeek(plays: Bool) async throws {
        let options = KSOptions()
        options.isAccurateSeek = true
        options.isLoopPlay = false
        let engine = KSAVPlayer(url: fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await waitFor("seekable AVPlayerItem") { engine.isReadyToPlay && engine.seekable }
        let item = try #require(engine.player.currentItem)
        // Start from the opposite intent so the command must take effect.
        if !plays { engine.play() }
        var result: Bool?
        engine.seek(time: 1) { result = $0 }
        try #require(result == nil)
        if plays { engine.play() } else { engine.pause() }

        NotificationCenter.default.post(name: .AVPlayerItemDidPlayToEndTime, object: item)
        #expect(engine.playbackState == .seeking)
        try await waitFor("AVPlayer seek completion") { result != nil }
        #expect(result == true)
        #expect(engine.playbackState == (plays ? .playing : .paused))
        if plays {
            try await waitFor("AVPlayer advancing after seek") { engine.player.currentTime().seconds > 1.1 }
        } else {
            #expect(engine.player.rate == 0)
        }
    }

    @Test func currentAVItemEOFDoesNotAdvanceDuringSeek() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.isLoopPlay = false
        options.isAccurateSeek = true
        options.firstPlayerTypeOverride = KSAVPlayer.self
        let original = fixture("silent.mp4")
        let next = fixture("variants.mp4")
        let layer = KSPlayerLayer(url: original, isAutoPlay: false, options: options)
        defer { layer.stop() }
        layer.set(urls: [original, next], options: options)
        layer.prepareToPlay()
        let engine = try #require(layer.player as? KSAVPlayer)
        try await waitFor("seekable AVPlayerItem") { engine.isReadyToPlay && engine.seekable }
        let item = try #require(engine.player.currentItem)
        var result: Bool?
        layer.seek(time: 1, autoPlay: false) { result = $0 }
        try #require(engine.playbackState == .seeking)

        NotificationCenter.default.post(name: .AVPlayerItemDidPlayToEndTime, object: item)
        #expect(layer.url == original)
        #expect(engine.playbackState == .seeking)
        try await waitFor("AVPlayer seek completion") { result != nil }
        #expect(result == true)
        #expect(engine.player.currentItem === item)

        NotificationCenter.default.post(name: .AVPlayerItemDidPlayToEndTime, object: item)
        #expect(layer.url == next)
    }

    @Test func failureNotificationWithoutAnErrorStartsFallback() throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.videoDisable = true
        options.firstPlayerTypeOverride = KSAVPlayer.self
        options.secondPlayerTypeOverride = KSMEPlayer.self
        let layer = KSPlayerLayer(url: fixture("silent.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let primary = try #require(layer.player as? KSAVPlayer)
        let item = ControllablePlayerItem(asset: AVMutableComposition())
        primary.player.replaceCurrentItem(with: item)
        try #require(primary.player.currentItem === item)

        NotificationCenter.default.post(name: .AVPlayerItemFailedToPlayToEndTime, object: item)

        #expect(layer.player is KSMEPlayer)
        #expect(layer.state != .playedToTheEnd)
    }

    @Test func failedItemStatusWithoutAnErrorNotifiesTheDelegate() throws {
        let player = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { player.shutdown() }
        let probe = FinishProbe()
        player.delegate = probe
        let item = ControllablePlayerItem(asset: AVMutableComposition())
        player.player.replaceCurrentItem(with: item)
        try #require(player.player.currentItem === item)

        item.fail()

        try #require(probe.errors.count == 1)
        #expect(probe.errors[0] != nil)
    }

    @Test func shutdownClearsTheQueueAfterLoopingIsTurnedOff() async throws {
        let options = KSOptions()
        options.isLoopPlay = true
        let player = KSAVPlayer(url: fixture("silent.mp4"), options: options)
        defer { player.shutdown() }
        try await prepareLoopingPlayer(player)

        options.isLoopPlay = false
        player.shutdown()

        #expect(player.player.items().isEmpty)
        #expect(player.player.currentItem == nil)
    }

    @Test(arguments: [false, true])
    func preparingAfterLoopingIsTurnedOffLeavesOnlyTheNewItem(changesURL: Bool) async throws {
        let options = KSOptions()
        options.isLoopPlay = true
        let originalURL = fixture("silent.mp4")
        let player = KSAVPlayer(url: originalURL, options: options)
        defer { player.shutdown() }
        try await prepareLoopingPlayer(player)
        let replicas = player.player.items()

        options.isLoopPlay = false
        let expectedURL = changesURL ? fixture("variants.mp4") : originalURL
        if changesURL {
            player.replace(url: expectedURL, options: options)
        }
        player.prepareToPlay()

        let currentItem = try #require(player.player.currentItem)
        #expect((currentItem.asset as? AVURLAsset)?.url == expectedURL)
        #expect(player.player.items() == [currentItem])
        #expect(!replicas.contains { $0 === currentItem })
    }

    @Test func ksavPlayerRetryAfterMidStreamErrorFiresReadyToPlayAndRunsPendingSeek() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.disableFallbackPlayer = true
        options.isAccurateSeek = true
        options.firstPlayerTypeOverride = KSAVPlayer.self
        let layer = KSPlayerLayer(url: fixture("silent.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let engine = try #require(layer.player as? KSAVPlayer)

        layer.play()
        try await waitFor("first readyToPlay") { engine.isReadyToPlay }
        let firstItem = try #require(engine.player.currentItem)

        layer.finish(player: engine, error: terminalHTTPError(404))
        try #require(layer.state == .error)
        #expect(engine.isReadyToPlay)

        // A user retry after the mid-stream error must reopen the engine, not
        // report the failed item as ready and finished.
        layer.play()
        #expect(!engine.isReadyToPlay, "Retry must clear the failed item's ready state")
        #expect(layer.state != .bufferFinished)
        let retryItem = try #require(engine.player.currentItem)
        #expect(retryItem !== firstItem, "Retry must replace the failed item")
        layer.seek(time: 1, autoPlay: false) { _ in }

        try await waitFor("second readyToPlay") { engine.isReadyToPlay }
        try await waitFor("pending seek applied") { abs(engine.player.currentTime().seconds - 1) < 0.25 }
    }

    @Test func mePlayerRetryAfterMidStreamErrorShutsDownPriorTracksAndResetsReadyState() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.disableFallbackPlayer = true
        options.videoDisable = true
        options.firstPlayerTypeOverride = KSMEPlayer.self
        let layer = KSPlayerLayer(url: fixture("loop-subtitles.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let engine = try #require(layer.player as? KSMEPlayer)

        layer.play()
        try await waitFor("first readyToPlay") { engine.isReadyToPlay }
        let item = try #require(Mirror(reflecting: engine).descendant("playerItem") as? MEPlayerItem)
        let priorTracks = try #require(
            Mirror(reflecting: item).descendant("allPlayerItemTracks") as? [any PlayerItemTrackProtocol]
        )
        try #require(!priorTracks.isEmpty)
        try #require(priorTracks.allSatisfy { codecState(of: $0) != .closed })

        layer.finish(player: engine, error: terminalHTTPError(404))
        try #require(layer.state == .error)

        layer.play()
        #expect(!engine.isReadyToPlay, "Retry must clear the failed item's ready state")
        try await waitFor("prior tracks shut down") {
            priorTracks.allSatisfy { codecState(of: $0) == .closed }
        }
        try await waitFor("second readyToPlay") { engine.isReadyToPlay }
    }

    @Test func ksavPlayerFailedNotificationRetryKeepsAPendingPausedSeekPaused() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.disableFallbackPlayer = true
        options.isAccurateSeek = true
        options.firstPlayerTypeOverride = KSAVPlayer.self
        let layer = KSPlayerLayer(url: fixture("silent.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let engine = try #require(layer.player as? KSAVPlayer)

        layer.play()
        try await waitFor("first readyToPlay") { engine.isReadyToPlay }
        try await waitFor("playing") { engine.playbackState == .playing }
        let firstItem = try #require(engine.player.currentItem)

        // Drive the same notification AVFoundation posts for a real mid-stream
        // failure, instead of calling the layer's finish delegate directly.
        NotificationCenter.default.post(
            name: .AVPlayerItemFailedToPlayToEndTime,
            object: firstItem,
            userInfo: [AVPlayerItemFailedToPlayToEndTimeErrorKey: terminalHTTPError(404)]
        )
        try await waitFor("error state") { layer.state == .error }
        #expect(layer.player === engine)

        // Retry, then queue a paused seek while the replacement is still
        // opening. The stale `.playing` of the failed attempt used to make the
        // replacement resume on its own once it became playable.
        layer.prepareToPlay()
        #expect(!engine.isReadyToPlay, "Retry must clear the failed item's ready state")
        layer.seek(time: 1, autoPlay: false) { _ in }

        try await waitFor("second readyToPlay") { engine.isReadyToPlay }
        try await waitFor("pending seek applied") { abs(engine.player.currentTime().seconds - 1) < 0.25 }
        #expect(!engine.isPlaying, "A paused pending seek must not start playback")
        #expect(engine.player.rate == 0, "A paused pending seek must leave the player paused")
    }

    @Test func mePlayerRetryOpensEvenWhenTheFailedReaderIsBlockedOnAFullQueue() async throws {
        let options = SmallFrameBufferOptions()
        options.registerRemoteControll = false
        options.disableFallbackPlayer = true
        options.syncDecodeVideo = true
        options.syncDecodeAudio = true
        options.hardwareDecode = false
        options.firstPlayerTypeOverride = KSMEPlayer.self
        let layer = KSPlayerLayer(url: fixture("loop-subtitles.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let engine = try #require(layer.player as? KSMEPlayer)

        layer.play()
        try await waitFor("first readyToPlay") { engine.isReadyToPlay }
        // Stop consuming frames so the demux thread blocks pushing into a full
        // synchronous decode queue, like a failed reader that never returns.
        layer.pause()

        let firstItem = try #require(Mirror(reflecting: engine).descendant("playerItem") as? MEPlayerItem)
        let priorTracks = try #require(
            Mirror(reflecting: firstItem).descendant("allPlayerItemTracks") as? [any PlayerItemTrackProtocol]
        )
        try await waitFor("blocked producer") {
            priorTracks.contains {
                ($0.mediaType == .video || $0.mediaType == .audio) && $0.frameCount >= $0.frameMaxCount
            }
        }

        // Fail the attempt while its serial operation queue is still blocked,
        // then retry. Reusing the item would queue the reopen behind the
        // blocked reader and never report ready again.
        layer.finish(player: engine, error: terminalHTTPError(404))
        try #require(layer.state == .error)
        layer.play()
        #expect(!engine.isReadyToPlay, "Retry must not reuse the blocked item")

        let retryItem = try #require(Mirror(reflecting: engine).descendant("playerItem") as? MEPlayerItem)
        #expect(retryItem !== firstItem, "Retry must install a fresh item")
        try await waitFor("retry readyToPlay despite the blocked reader") { engine.isReadyToPlay }
        #expect(layer.state != .error)
    }

    private func terminalHTTPError(_ status: Int) -> NSError {
        let underlying = NSError(domain: "CoreMediaErrorDomain", code: -1,
                                 userInfo: ["NSDescription": "HTTP \(status): unavailable"])
        return NSError(domain: NSURLErrorDomain, code: NSURLErrorResourceUnavailable,
                       userInfo: [NSUnderlyingErrorKey: underlying])
    }

    private func codecState(of track: any PlayerItemTrackProtocol) -> MECodecState? {
        var mirror: Mirror? = Mirror(reflecting: track)
        while let current = mirror {
            if let state = current.descendant("_state") as? MECodecState {
                return state
            }
            mirror = current.superclassMirror
        }
        return nil
    }

    private func waitFor(_ description: String, until matches: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while !matches() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
            try await Task.sleep(for: .milliseconds(5))
        }
    }

    private func prepareLoopingPlayer(_ player: KSAVPlayer) async throws {
        player.prepareToPlay()
        player.play()

        let deadline = ContinuousClock.now + .seconds(20)
        while player.player.items().count < 2 {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for AVPlayerLooper replicas")
            try await Task.sleep(for: .milliseconds(5))
        }
    }

    @Test(arguments: [false, true])
    func capacityTimerRunsInCommonModes(createdInBackground: Bool) async throws {
        let url = fixture("german.ts")
        let item: MEPlayerItem
        if createdInBackground {
            item = await Task.detached { MEPlayerItem(url: url, options: KSOptions()) }.value
        } else {
            item = MEPlayerItem(url: url, options: KSOptions())
        }
        let probe = CapacityProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()

        let deadline = ContinuousClock.now + .seconds(20)
        while probe.updates == 0 {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for a capacity update on main")
            try await Task.sleep(for: .milliseconds(5))
        }

        let previousUpdates = probe.updates
        runTrackingMode { probe.updates > previousUpdates }
        #expect(probe.updates > previousUpdates, "Timed out waiting for a capacity update in tracking mode")
        #expect(probe.lastUpdateWasOnMainThread)
    }

    private func runTrackingMode(until didUpdate: () -> Bool) {
        let mode = CFRunLoopMode(rawValue: "SwiftKSPlayerLifecycleTests.capacityTracking" as CFString)
        CFRunLoopAddCommonMode(CFRunLoopGetMain(), mode)
        let deadline = ContinuousClock.now + .seconds(20)
        while !didUpdate(), ContinuousClock.now < deadline {
            if CFRunLoopRunInMode(mode, 0.05, false) == .finished { break }
        }
    }

    private func fixture(_ name: String) -> URL {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
    }
}

private final class ControllablePlayerItem: AVPlayerItem {
    private let statusLock = NSLock()
    private var reportedStatus: AVPlayerItem.Status = .unknown
    override var status: AVPlayerItem.Status { statusLock.withLock { reportedStatus } }
    override var error: Error? { nil }

    func fail() {
        willChangeValue(forKey: "status")
        statusLock.withLock { reportedStatus = .failed }
        didChangeValue(forKey: "status")
    }
}

@MainActor
private final class FinishProbe: MediaPlayerDelegate {
    private(set) var errors: [Error?] = []

    func readyToPlay(player _: some MediaPlayerProtocol) {}
    func changeLoadState(player _: some MediaPlayerProtocol) {}
    func changeBuffering(player _: some MediaPlayerProtocol, progress _: Int) {}
    func playBack(player _: some MediaPlayerProtocol, loopCount _: Int) {}
    func finish(player _: some MediaPlayerProtocol, error: Error?) { errors.append(error) }
}

private final class SmallFrameBufferOptions: KSOptions {
    // A tiny frame queue fills between capacity-timer ticks, so the demux
    // thread deterministically blocks inside a synchronous decode push.
    override func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive _: Bool) -> UInt8 { 4 }
    override func audioFrameMaxCount(fps _: Float, channelCount _: Int) -> UInt8 { 4 }
}

private final class CapacityProbe: MEPlayerDelegate {
    private let lock = NSLock()
    private var updateCount = 0
    private var updateWasOnMainThread = false
    var updates: Int { lock.withLock { updateCount } }
    var lastUpdateWasOnMainThread: Bool { lock.withLock { updateWasOnMainThread } }

    func sourceDidChange(_: MEPlayerItem, loadingState _: LoadingState) {
        lock.withLock {
            updateCount += 1
            updateWasOnMainThread = Thread.isMainThread
        }
    }

    func sourceDidOpened(_: MEPlayerItem) {}
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { Issue.record("Demux failed: \(error)") }
    func sourceDidFinished(_: MEPlayerItem) {}
    func sourceDidChange(oldBitRate _: Int64, newBitrate _: Int64) {}
}
