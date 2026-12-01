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

    required init(url: URL, options: KSOptions) {}
    func replace(url: URL, options: KSOptions) {}
    func prepareToPlay() { preparations += 1 }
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
}
