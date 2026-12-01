import AVFoundation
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
}
