import AppKit
import AVKit
import PlaybackTestSupport
import Testing
@testable import Appleplayer
@testable import KSPlayer

// Drive the read-only AVKit property through KVO without opening a floating
// window. The bridge still subscribes to the same controller key path.
private final class TestPiPController: KSPictureInPictureController {
    private var active = false
    override var isPictureInPictureActive: Bool { active }
    override var isPictureInPicturePossible: Bool { true }

    func reportActive(_ active: Bool) {
        let key = #keyPath(AVPictureInPictureController.isPictureInPictureActive)
        willChangeValue(forKey: key)
        self.active = active
        didChangeValue(forKey: key)
    }

    override func startPictureInPicture() {}
    override func stopPictureInPicture() {}
}

private final class TestAVPlayer: KSAVPlayer {
    let testController = TestPiPController(contentSource: .init(playerLayer: AVPlayerLayer()))
    override var pipController: KSPictureInPictureController? { testController }
}

@MainActor
@Suite(.mediaFixture)
struct AVKitPiPSleepAssertionTests {
    @Test func avkitPiPKeepsTheDisplayAwakeWhilePlayingInAMinimizedWindow() async throws {
        let view = ApplePlayerView(frame: .zero)
        let window = PlaybackTestWindow(contentRect: .zero, styleMask: [.titled, .miniaturizable], backing: .buffered, defer: true)
        window.isReleasedWhenClosed = false
        window.contentView = view
        defer {
            try? view.close()
            window.close()
        }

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
        // The app leaves display sleep to Go; this test drives the layer's
        // own assertion logic as a standalone KSPlayer consumer would.
        layer.managesDisplaySleep = true
        let engine = TestAVPlayer(url: layer.url, options: layer.options)
        layer.player = engine
        view.pause()
        engine.play()
        try #require(layer.holdsSleepAssertion)

        let controller = engine.testController
        controller.reportActive(true)
        window.testIsMiniaturized = true
        NotificationCenter.default.post(name: NSWindow.didMiniaturizeNotification, object: window)
        #expect(layer.holdsSleepAssertion)

        // AVKit controls can pause and resume the engine directly.
        engine.pause()
        #expect(!layer.holdsSleepAssertion)
        engine.play()
        #expect(layer.holdsSleepAssertion)

        controller.reportActive(false)
        await deliverPiPObservation()
        #expect(!layer.holdsSleepAssertion)
        controller.reportActive(true)
        await deliverPiPObservation()
        #expect(layer.holdsSleepAssertion)
        controller.reportActive(false)
        await deliverPiPObservation()
        #expect(!layer.holdsSleepAssertion)

        // A layer-initiated start updates the assertion before AVKit reports active.
        try view.togglePictureInPicture()
        #expect(layer.holdsSleepAssertion)
        try view.togglePictureInPicture()
        #expect(!layer.holdsSleepAssertion)

        controller.reportActive(true)
        await deliverPiPObservation()
        #expect(layer.holdsSleepAssertion)
        view.stop()
        #expect(!layer.holdsSleepAssertion)
    }

    private func deliverPiPObservation() async {
        // The Combine observer schedules its delivery on the main queue.
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
    }
}
