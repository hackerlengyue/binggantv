import AVFoundation
import AppKit
import PlaybackTestSupport
import Testing
@testable import Appleplayer
@testable import KSPlayer

/// Accepts every resource request of a custom-scheme `AVURLAsset` and holds it
/// open until released, so the asset never finishes loading. This models a
/// stalled CDN connection on the live player's shared asset.
private final class HangingResourceLoader: NSObject, AVAssetResourceLoaderDelegate, @unchecked Sendable {
    private let lock = NSLock()
    private var held: [AVAssetResourceLoadingRequest] = []
    private var requestCountStorage = 0

    var requestCount: Int { lock.withLock { requestCountStorage } }
    var isHoldingRequests: Bool { lock.withLock { !held.isEmpty } }

    func resourceLoader(
        _: AVAssetResourceLoader,
        shouldWaitForLoadingOfRequestedResource loadingRequest: AVAssetResourceLoadingRequest
    ) -> Bool {
        lock.withLock {
            held.append(loadingRequest)
            requestCountStorage += 1
        }
        return true
    }

    /// Fails the held requests so AVFoundation can tear the load down.
    func releaseHeldRequests() {
        let requests = lock.withLock { () -> [AVAssetResourceLoadingRequest] in
            defer { held.removeAll() }
            return held
        }
        for request in requests {
            request.finishLoading(with: NSError(domain: "kankan-cancel-test", code: -1))
        }
    }
}

@MainActor
struct DisplaySleepAndThumbnailCancellationTests {
    private func makeLayer() -> KSPlayerLayer {
        let options = KSOptions()
        options.registerRemoteControll = false
        return KSPlayerLayer(url: URL(fileURLWithPath: "/unused.mp4"), isAutoPlay: false, options: options)
    }

    private func makeWindow() -> PlaybackTestWindow {
        PlaybackTestWindow(contentRect: .zero, styleMask: [.titled, .miniaturizable], backing: .buffered, defer: true)
    }

    private func makeStalledGenerator(
        schemeURL: String,
        loader: HangingResourceLoader,
        queue: DispatchQueue
    ) throws -> AVAssetImageGenerator {
        let url = try #require(URL(string: schemeURL))
        let asset = AVURLAsset(url: url)
        asset.resourceLoader.setDelegate(loader, queue: queue)
        return AVAssetImageGenerator(asset: asset)
    }

    @Test func applePlayerViewNeverOwnsTheDisplaySleepAssertion() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        try view.open(req: OpenRequest(
            url: "/unused.mp4", engine: "avplayer", userAgent: "", referer: "", preferredDPI: "",
            timeoutSec: 0, forceAVSync: false, hardwareDecode: false, secondOpen: false,
            miniBufferSec: 0.8, autoDeinterlace: false, deinterlaceDoubleRate: false,
            rtspOverTCP: false, audioDelayMs: 0, qualityEnhance: false, frameInterp: false,
            aspectMode: 0, autoPlay: false, volume: 1, muted: false, rate: 1,
            videoRotateDeg: 0, videoFlipH: false, videoFlipV: false, videoZoom: 1,
            videoBrightness: 0, videoContrast: 0, videoSaturation: 0,
            loopFile: false, abLoopA: -1, abLoopB: -1, liveStream: false, lowMemoryProfile: false
        ))
        let layer = try #require(view.playerLayer)
        // Go's desktop_media_power.go owns macOS display wake locks for the
        // player; the layer must not acquire a second NoDisplaySleep assertion.
        #expect(layer.managesDisplaySleep == false)
    }

    @Test func hiddenPlaybackWindowReleasesTheDisplaySleepAssertion() throws {
        let layer = makeLayer()
        defer { layer.stop() }
        let window = makeWindow()
        layer.setPlaybackWindow(window)
        #expect(!layer.playbackWindowHidden)

        layer.setPlaybackSleepPrevention(true)
        try #require(layer.holdsSleepAssertion)

        // orderOut hides the window and drops it from the visible set; the
        // window server reports that through didChangeOcclusionState.
        window.orderOutForTest()
        NotificationCenter.default.post(name: NSWindow.didChangeOcclusionStateNotification, object: window)
        #expect(layer.playbackWindowHidden)
        #expect(!layer.holdsSleepAssertion)

        window.orderFrontForTest()
        NotificationCenter.default.post(name: NSWindow.didChangeOcclusionStateNotification, object: window)
        #expect(!layer.playbackWindowHidden)
        #expect(layer.holdsSleepAssertion)

        // A visible window fully covered by others is occluded, not awake.
        window.testOcclusionState = []
        NotificationCenter.default.post(name: NSWindow.didChangeOcclusionStateNotification, object: window)
        #expect(layer.playbackWindowHidden)
        #expect(!layer.holdsSleepAssertion)
    }

    @Test func outdatedPlaybackWindowNotificationsAreIgnored() throws {
        let layer = makeLayer()
        defer { layer.stop() }
        let first = makeWindow()
        let second = makeWindow()
        layer.setPlaybackWindow(first)
        layer.setPlaybackWindow(second)
        #expect(!layer.playbackWindowHidden)

        // The previous window must not drive the assertion after a swap.
        first.orderOutForTest()
        NotificationCenter.default.post(name: NSWindow.didChangeOcclusionStateNotification, object: first)
        #expect(!layer.playbackWindowHidden)

        layer.setPlaybackWindow(nil)
        #expect(layer.playbackWindowHidden)

        // Closing the current window also counts as hidden.
        layer.setPlaybackWindow(second)
        NotificationCenter.default.post(name: NSWindow.willCloseNotification, object: second)
        #expect(layer.playbackWindowHidden)
    }

    @Test func preCancelledImageRequestSubmitsNoGeneratorWork() async throws {
        let loader = HangingResourceLoader()
        defer { loader.releaseHeldRequests() }
        let generator = try makeStalledGenerator(
            schemeURL: "kankan-cancel-test://stream/pre-cancelled.mp4",
            loader: loader,
            queue: DispatchQueue(label: "kankan-cancel-test.pre-cancelled")
        )
        let player = KSAVPlayer(url: URL(fileURLWithPath: "/unused.mp4"), options: KSOptions())

        // This test runs on the main actor, so the task cannot start before
        // cancel() below: cancellation arrives before imageCancellably runs.
        let task = Task { @MainActor in
            try await player.imageCancellably(using: generator, at: .zero)
        }
        task.cancel()
        await #expect(throws: CancellationError.self) {
            _ = try await task.value
        }

        // A pre-cancelled request must not submit any generator work, so the
        // stalled asset's resource loader is never asked for a byte.
        try await Task.sleep(for: .milliseconds(100))
        #expect(loader.requestCount == 0)
    }

    @Test func inFlightImageRequestUnwindsWithoutWaitingForTheStalledAsset() async throws {
        let loader = HangingResourceLoader()
        defer { loader.releaseHeldRequests() }
        let generator = try makeStalledGenerator(
            schemeURL: "kankan-cancel-test://stream/in-flight.mp4",
            loader: loader,
            queue: DispatchQueue(label: "kankan-cancel-test.in-flight")
        )
        let player = KSAVPlayer(url: URL(fileURLWithPath: "/unused.mp4"), options: KSOptions())

        let task = Task { @MainActor in
            try await player.imageCancellably(using: generator, at: .zero)
        }
        // Wait until the generator's asset load reached the loader, so the
        // request is genuinely in flight and stalled.
        let deadline = ContinuousClock.now + .seconds(5)
        while loader.requestCount == 0, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(loader.requestCount > 0)
        #expect(loader.isHoldingRequests)

        let start = ContinuousClock.now
        task.cancel()
        await #expect(throws: CancellationError.self) {
            _ = try await task.value
        }
        let elapsed = ContinuousClock.now - start
        // The awaiting task must unwind at once: the loader still holds the
        // asset open, so waiting for AVAssetImageGenerator's completion — as
        // its async image(at:) does — would never return.
        #expect(elapsed < .milliseconds(200))
        #expect(loader.isHoldingRequests)
    }
}
