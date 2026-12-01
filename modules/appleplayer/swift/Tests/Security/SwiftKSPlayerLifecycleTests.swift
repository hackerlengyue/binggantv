import AVFoundation
import Testing
@testable import KSPlayer

@MainActor
struct SwiftKSPlayerLifecycleTests {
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
