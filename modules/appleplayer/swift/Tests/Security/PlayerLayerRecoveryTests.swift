import AVFoundation
import AppKit
import MediaPlayer
import PlaybackTestSupport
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
    var replacements: [URL] = []
    var plays = 0
    var stopped = false
    var seeks: [TimeInterval] = []
    var failureOnPrepare: Error?
    var onPrepare: (@MainActor () -> Void)?
    var onSeek: ((@escaping (Bool) -> Void) -> Void)?

    required init(url: URL, options: KSOptions) {}
    func replace(url: URL, options: KSOptions) { replacements.append(url) }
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
    func play() {
        plays += 1
        playbackState = .playing
    }
    func pause() { playbackState = .paused }
    func seek(time: TimeInterval, completion: @escaping (Bool) -> Void) {
        seeks.append(time)
        currentPlaybackTime = time
        if let onSeek {
            onSeek(completion)
        } else {
            completion(true)
        }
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

private final class PreparingLayer: KSPlayerLayer {
    private(set) var prepareCalls = 0

    override func prepareToPlay() {
        MainActor.assumeIsolated { prepareCalls += 1 }
        super.prepareToPlay()
    }
}

@MainActor
private final class PlaybackTickProbe: KSPlayerLayerDelegate {
    private(set) var timeUpdates = 0
    private(set) var states: [KSPlayerState] = []

    var onState: ((KSPlayerLayer, KSPlayerState) -> Void)?
    var onTime: ((KSPlayerLayer, TimeInterval, TimeInterval) -> Void)?
    var onFinish: ((KSPlayerLayer, Error?) -> Void)?

    func player(layer: KSPlayerLayer, state: KSPlayerState) {
        states.append(state)
        onState?(layer, state)
    }
    func player(layer: KSPlayerLayer, currentTime: TimeInterval, totalTime: TimeInterval) {
        timeUpdates += 1
        onTime?(layer, currentTime, totalTime)
    }
    func player(layer: KSPlayerLayer, finish error: Error?) { onFinish?(layer, error) }
    func player(layer _: KSPlayerLayer, bufferedCount _: Int, consumeTime _: TimeInterval) {}
}

@MainActor
struct PlayerLayerRecoveryTests {
    private func makeLayer(autoplay: Bool) -> KSPlayerLayer {
        KSPlayerLayer(url: URL(fileURLWithPath: "/unused.mp4"), isAutoPlay: autoplay, options: recordingOptions())
    }

    private func recordingOptions() -> KSOptions {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.firstPlayerTypeOverride = RecordingPlayer.self
        options.secondPlayerTypeOverride = BackupPlayer.self
        return options
    }

    @Test func firstPlayDispatchedThroughPrepareOverride() throws {
        let layer = PreparingLayer(url: URL(fileURLWithPath: "/unused.mp4"), isAutoPlay: false, options: recordingOptions())
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        #expect(layer.prepareCalls == 0)
        layer.play()
        #expect(layer.prepareCalls == 1)
        #expect(engine.preparations == 1)
        engine.becomeReady()
        #expect(engine.plays == 1)
        #expect(layer.state == .bufferFinished)
    }

    @Test(arguments: [false, true])
    func autoplayReplacementDispatchedThroughPrepareOverride(changesEngine: Bool) throws {
        let layer = PreparingLayer(url: URL(fileURLWithPath: "/initial.mp4"),
                                   isAutoPlay: false, options: recordingOptions())
        defer { layer.stop() }
        layer.play()
        let options = recordingOptions()
        if changesEngine { options.firstPlayerTypeOverride = BackupPlayer.self }
        layer.set(url: URL(fileURLWithPath: "/replacement.mp4"), options: options)

        let engine = try #require(layer.player as? RecordingPlayer)
        #expect(layer.prepareCalls == 2)
        #expect(engine.preparations == (changesEngine ? 1 : 2))
        engine.becomeReady()
        #expect(engine.isPlaying)
    }

    @Test(arguments: [false, true])
    func playAtEOFTargetsQueuedReplacement(pauseBeforeUpdate: Bool) async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        layer.finish(player: engine, error: nil)
        layer.pause()
        engine.onSeek = { _ in Issue.record("Play sought the replaced item") }
        engine.onPrepare = { [weak engine] in engine?.becomeReady() }
        let next = URL(fileURLWithPath: "/replacement.mp4")
        let box = LayerBox(layer)
        let options = layer.options
        try submitOffMain { box.layer.set(url: next, options: options) }

        layer.play()
        if pauseBeforeUpdate { layer.pause() }
        #expect(layer.state == .paused)
        await drainMainQueue()
        #expect(layer.url == next)
        #expect(engine.seeks.isEmpty)
        #expect(engine.preparations == (pauseBeforeUpdate ? 1 : 2))
        #expect(engine.isPlaying == !pauseBeforeUpdate)
    }

    @Test(arguments: [false, true])
    func EOFAdvancesUsingTheAppliedPlaylist(clearsPlaylist: Bool) async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let oldNext = URL(fileURLWithPath: "/old-next.mp4")
        let newNext = URL(fileURLWithPath: "/new-next.mp4")
        let options = layer.options
        layer.set(urls: [original, oldNext], options: options)
        engine.becomeReady()
        let box = LayerBox(layer)
        try submitOffMain { box.layer.set(urls: clearsPlaylist ? [] : [original, newNext], options: options) }

        layer.finish(player: engine, error: nil)
        #expect(layer.state == .playedToTheEnd)
        #expect(layer.url == original)
        await drainMainQueue()

        if clearsPlaylist {
            #expect(layer.url == original)
            #expect(engine.replacements.isEmpty)
            layer.play()
            #expect(engine.seeks == [0])
            #expect(layer.state == .bufferFinished)
        } else {
            #expect(engine.replacements == [newNext])
            #expect(layer.url == newNext)
        }
    }

    @Test func retainingTheCurrentPlaylistItemKeepsAQueuedStop() async throws {
        let layer = makeLayer(autoplay: true)
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        layer.pause()
        let box = LayerBox(layer)
        try submitOffMain { box.layer.stop() }
        layer.set(urls: [layer.url, URL(fileURLWithPath: "/next.mp4")], options: layer.options)
        await drainMainQueue()

        #expect(engine.stopped)
        #expect(engine.replacements.isEmpty)
        #expect(layer.state == .initialized)
    }

    @Test(arguments: [false, true])
    func rejectingAQueuedEOFSeekReconsidersPlay(pauseBeforeRejection: Bool) async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        layer.finish(player: engine, error: nil)
        layer.pause()
        engine.seekable = false
        let box = LayerBox(layer)
        var seekResult: Bool?
        try submitOffMain { box.layer.seek(time: 7, autoPlay: false) { seekResult = $0 } }
        layer.play()
        if pauseBeforeRejection { layer.pause() }
        #expect(engine.seeks.isEmpty)
        try await waitFor("rejected seek") { seekResult != nil }

        #expect(seekResult == false)
        #expect(engine.seeks == (pauseBeforeRejection ? [] : [0]))
        #expect(layer.state == (pauseBeforeRejection ? .paused : .bufferFinished))
    }

    @Test func pauseFromFinalTimeCallbackKeepsEOFRewind() throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        let probe = PlaybackTickProbe()
        probe.onTime = { layer, current, duration in
            if current == duration { layer.pause() }
        }
        layer.delegate = probe

        layer.finish(player: engine, error: nil)
        #expect(layer.state == .paused)
        #expect(!probe.states.contains(.playedToTheEnd))
        layer.play()
        #expect(engine.seeks == [0])
        #expect(layer.state == .bufferFinished)
    }

    @Test(arguments: [1, -1])
    func queuedPlaylistSkipsResolveInOrder(direction: Int) async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let middle = URL(fileURLWithPath: "/middle.mp4")
        let last = URL(fileURLWithPath: "/last.mp4")
        let first = layer.url
        layer.set(urls: [first, middle, last], options: layer.options)
        if direction == -1 {
            layer.set(url: last, options: layer.options)
        }
        let box = LayerBox(layer)
        try submitOffMain {
            box.layer.navigatePlaylist(by: direction)
            box.layer.navigatePlaylist(by: direction)
        }
        let expectedURL = direction == 1 ? last : first
        await drainMainQueue()
        #expect(layer.url == expectedURL)
        #expect(Array(engine.replacements.suffix(2)) == [middle, expectedURL])
    }

    private func drainMainQueue() async {
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
    }

    @Test(arguments: [1, -1])
    func stopCancelsQueuedPlaylistNavigation(direction: Int) async throws {
        let layer = makeLayer(autoplay: false)
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let neighbor = URL(fileURLWithPath: "/neighbor.mp4")
        layer.set(urls: direction == 1 ? [original, neighbor] : [neighbor, original], options: layer.options)
        layer.set(url: original, options: layer.options)
        let replacements = engine.replacements
        let preparations = engine.preparations
        let box = LayerBox(layer)
        try submitOffMain { box.layer.navigatePlaylist(by: direction) }
        layer.stop()
        await drainMainQueue()

        #expect(layer.url == original)
        #expect(layer.state == .initialized)
        #expect(engine.replacements == replacements)
        #expect(engine.preparations == preparations)
    }

    @Test func nextUsesEarlierOffMainPlaylistEdit() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let original = layer.url
        let oldNeighbor = URL(fileURLWithPath: "/old-neighbor.mp4")
        let newNeighbor = URL(fileURLWithPath: "/new-neighbor.mp4")
        let options = layer.options
        layer.set(urls: [original, oldNeighbor], options: options)
        let box = LayerBox(layer)
        try submitOffMain {
            box.layer.set(urls: [original, newNeighbor], options: options)
        }
        layer.navigatePlaylist(by: 1)
        await drainMainQueue()

        #expect(layer.url == newNeighbor)
    }

    @Test func standaloneSelectionKeepsEarlierQueuedPlaylistMembership() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let selected = URL(fileURLWithPath: "/selected.mp4")
        let next = URL(fileURLWithPath: "/next.mp4")
        let options = layer.options
        let box = LayerBox(layer)
        try submitOffMain { box.layer.set(urls: [original, selected, next], options: options) }
        layer.set(url: selected, options: options)
        layer.navigatePlaylist(by: 1)
        await drainMainQueue()

        #expect(layer.url == next)
        #expect(engine.replacements == [selected, next])
    }

    @Test func prepareAndSeekFollowAQueuedPlaylistReplacement() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let next = URL(fileURLWithPath: "/playlist-first.mp4")
        let options = layer.options
        let box = LayerBox(layer)
        engine.onPrepare = { engine.becomeReady() }
        var sought: Bool?
        try submitOffMain {
            box.layer.set(urls: [next], options: options)
        }
        layer.prepareToPlay()
        layer.seek(time: 7, autoPlay: false) { sought = $0 }
        #expect(engine.preparations == 0)
        try await waitFor("playlist replacement and seek") { layer.url == next && sought != nil }
        #expect(engine.replacements == [next])
        #expect(engine.preparations == 1)
        #expect(engine.seeks == [7])
        #expect(sought == true)
    }

    @Test func queuedNextObservesThePlaylistBeforeALaterClear() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let next = URL(fileURLWithPath: "/next.mp4")
        let options = layer.options
        let box = LayerBox(layer)
        try submitOffMain {
            box.layer.set(urls: [original, next], options: options)
            box.layer.navigatePlaylist(by: 1)
            box.layer.set(urls: [], options: options)
        }
        await drainMainQueue()

        #expect(engine.replacements == [next])
        #expect(layer.url == next)
        layer.navigatePlaylist(by: -1)
        await drainMainQueue()
        #expect(engine.replacements == [next])
    }

    @Test(arguments: [1, -1], [false, true])
    func queuedPlaylistNavigationPreservesNewerPause(direction: Int, pauseOffMain: Bool) async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let neighbor = URL(fileURLWithPath: "/neighbor.mp4")
        layer.set(urls: direction == 1 ? [original, neighbor] : [neighbor, original], options: layer.options)
        layer.set(url: original, options: layer.options)
        layer.play()
        engine.becomeReady()
        try #require(engine.plays == 1)
        let box = LayerBox(layer)
        try submitOffMain { box.layer.navigatePlaylist(by: direction) }
        if pauseOffMain {
            try submitOffMain { box.layer.pause() }
        } else {
            layer.pause()
        }
        await drainMainQueue()

        #expect(layer.url == neighbor)
        #expect(layer.state == .paused)
        #expect(engine.playbackState == .paused)
        engine.becomeReady()
        #expect(engine.plays == 1)
        #expect(engine.playbackState == .paused)
    }

    @Test func mainThreadPreviousFollowsQueuedNext() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let next = URL(fileURLWithPath: "/next.mp4")
        layer.set(urls: [original, next], options: layer.options)
        let box = LayerBox(layer)
        try submitOffMain { box.layer.navigatePlaylist(by: 1) }
        layer.navigatePlaylist(by: -1)
        await drainMainQueue()

        #expect(engine.replacements == [next, original])
        #expect(layer.url == original)
    }

    @Test(arguments: [false, true])
    func playlistUpdateKeepsInFlightAutoplaySeek(clearsPlaylist: Bool) throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let next = URL(fileURLWithPath: "/next.mp4")
        layer.set(urls: [original, next], options: layer.options)
        layer.prepareToPlay()
        engine.becomeReady()
        layer.pause()
        var finishSeek: ((Bool) -> Void)?
        engine.onSeek = { finishSeek = $0 }
        var result: Bool?
        layer.seek(time: 3, autoPlay: true) { result = $0 }
        let updatedPlaylist = clearsPlaylist ? [] : [original, URL(fileURLWithPath: "/different-next.mp4")]
        layer.set(urls: updatedPlaylist, options: layer.options)
        let complete = try #require(finishSeek)
        complete(true)

        #expect(result == true)
        #expect(layer.url == original)
        #expect(engine.replacements.isEmpty)
        #expect(engine.seeks == [3])
        #expect(engine.plays == 1)
        #expect(layer.state == .bufferFinished)
        engine.delegate?.finish(player: engine, error: nil)
        #expect(layer.url == (updatedPlaylist.last ?? original))
    }

    @Test func newerSeekRejectsAnOlderQueuedTarget() async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()

        let box = LayerBox(layer)
        let submitted = DispatchSemaphore(value: 0)
        var olderResult: Bool?
        Thread.detachNewThread {
            box.layer.seek(time: 4, autoPlay: true) { olderResult = $0 }
            submitted.signal()
        }
        try #require(submitted.wait(timeout: .now() + 2) == .success)
        var newerResult: Bool?
        layer.seek(time: 9, autoPlay: true) { newerResult = $0 }
        try await waitFor("superseded seek completion") { olderResult != nil }
        #expect(olderResult == false)
        #expect(newerResult == true)
        #expect(engine.seeks == [9])
    }

    @Test(arguments: [false, true])
    func newerURLUpdateRejectsAnOlderQueuedURL(clearPlaylist: Bool) async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let older = URL(fileURLWithPath: "/older.mp4")
        let newer = URL(fileURLWithPath: "/newer.mp4")
        let box = LayerBox(layer)
        let submitted = DispatchSemaphore(value: 0)
        let queuedOptions = KSOptions()
        queuedOptions.registerRemoteControll = false
        queuedOptions.firstPlayerTypeOverride = RecordingPlayer.self
        Thread.detachNewThread {
            box.layer.set(url: older, options: queuedOptions)
            submitted.signal()
        }
        try #require(submitted.wait(timeout: .now() + 2) == .success)
        if clearPlaylist {
            layer.set(urls: [], options: layer.options)
        } else {
            layer.set(urls: [newer], options: layer.options)
        }
        try await Task.sleep(for: .milliseconds(100))
        #expect(layer.url == (clearPlaylist ? original : newer))
        #expect(engine.replacements == (clearPlaylist ? [] : [newer]))
    }

    @Test(arguments: [false, true])
    func prepareTargetsTheQueuedSource(prepareOnMain: Bool) async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let next = URL(fileURLWithPath: "/new.mp4")
        let options = layer.options
        let box = LayerBox(layer)
        try submitOffMain {
            box.layer.set(url: next, options: options)
            if !prepareOnMain { box.layer.prepareToPlay() }
        }
        if prepareOnMain { layer.prepareToPlay() }

        #expect(engine.preparations == 0)
        try await waitFor("new source preparation") { engine.preparations == 1 }
        #expect(engine.replacements == [next])
        #expect(layer.url == next)
    }

    @Test(arguments: [false, true])
    func seekTargetsTheQueuedSource(seekOnMain: Bool) async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.onPrepare = { engine.becomeReady() }
        let next = URL(fileURLWithPath: "/new.mp4")
        let options = layer.options
        let box = LayerBox(layer)
        var seekResult: Bool?
        let submitSeek = { box.layer.seek(time: 7, autoPlay: false) { seekResult = $0 } }
        try submitOffMain {
            box.layer.set(url: next, options: options)
            box.layer.prepareToPlay()
            if !seekOnMain { submitSeek() }
        }
        if seekOnMain { submitSeek() }

        #expect(engine.seeks.isEmpty)
        try await waitFor("seek on the new source") { seekResult != nil }
        #expect(seekResult == true)
        #expect(engine.seeks == [7])
        #expect(engine.replacements == [next])
        #expect(layer.url == next)
    }

    enum SourceChange: CaseIterable {
        case stop, reset, replace
    }

    @Test(arguments: SourceChange.allCases)
    func queuedSourceCommandsAreSuperseded(change: SourceChange) async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let older = URL(fileURLWithPath: "/older.mp4")
        let newer = URL(fileURLWithPath: "/newer.mp4")
        let options = layer.options
        let box = LayerBox(layer)
        var seekResult: Bool?
        try submitOffMain {
            box.layer.set(url: older, options: options)
            box.layer.prepareToPlay()
            box.layer.seek(time: 7, autoPlay: false) { seekResult = $0 }
        }
        switch change {
        case .stop:
            layer.stop()
        case .reset:
            let coordinator = KSVideoPlayer.Coordinator()
            coordinator.playerLayer = layer
            coordinator.resetPlayer()
        case .replace:
            layer.set(url: newer, options: options)
        }

        try await waitFor("superseded source seek") { seekResult != nil }
        #expect(seekResult == false)
        #expect(engine.seeks.isEmpty)
        #expect(engine.preparations == 0)
        #expect(engine.replacements == (change == .replace ? [newer] : []))
    }

    @Test func alreadySubmittedSeekPreventsEOFPlaylistAdvance() async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let next = URL(fileURLWithPath: "/next.mp4")
        layer.set(urls: [original, next], options: layer.options)
        engine.becomeReady()

        let box = LayerBox(layer)
        var seekResult: Bool?
        try submitOffMain {
            box.layer.seek(time: 7, autoPlay: false) { seekResult = $0 }
        }
        layer.finish(player: engine, error: nil)
        #expect(layer.url == original)
        try await waitFor("previously submitted seek") { seekResult != nil }
        #expect(seekResult == true)
        #expect(engine.seeks == [7])
        #expect(engine.replacements.isEmpty)

        layer.finish(player: engine, error: nil)
        #expect(layer.url == next)
    }

    @Test(arguments: [false, true])
    func eofBeforeQueuedSeekDefersPlayUntilItsResult(seekSucceeds: Bool) async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        layer.set(urls: [original, URL(fileURLWithPath: "/next.mp4")], options: layer.options)
        engine.becomeReady()
        layer.pause()
        engine.playbackState = .finished
        engine.onSeek = { $0(engine.seeks.last == 0 || seekSucceeds) }

        let box = LayerBox(layer)
        var result: Bool?
        try submitOffMain { box.layer.seek(time: 7, autoPlay: false) { result = $0 } }
        layer.finish(player: engine, error: nil)
        layer.play()
        #expect(engine.playbackState == .finished)
        try await waitFor("seek and deferred Play") { result != nil }

        #expect(result == seekSucceeds)
        #expect(engine.seeks == (seekSucceeds ? [7] : [7, 0]))
        #expect(engine.isPlaying)
        #expect(layer.url == original)
    }

    @Test func playAfterPausedEOFSeekResumesAtTheSeekTarget() throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        engine.playbackState = .finished
        layer.finish(player: engine, error: nil)
        try #require(layer.state == .playedToTheEnd)

        engine.onSeek = { completion in
            engine.pause()
            completion(true)
        }
        layer.seek(time: 7, autoPlay: false) { #expect($0) }
        #expect(layer.state == .paused)
        layer.play()
        #expect(engine.seeks == [7])
        #expect(engine.currentPlaybackTime == 7)
        #expect(engine.isPlaying)
    }

    @Test func activeSeekPreventsEOFPlaylistAdvance() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let original = layer.url
        let next = URL(fileURLWithPath: "/next.mp4")
        layer.set(urls: [original, next], options: layer.options)
        engine.becomeReady()
        var finishSeek: ((Bool) -> Void)?
        engine.onSeek = { finishSeek = $0 }
        var result: Bool?

        layer.seek(time: 3, autoPlay: false) { result = $0 }
        let complete = try #require(finishSeek)
        engine.delegate?.finish(player: engine, error: nil)
        #expect(layer.url == original)
        #expect(result == nil)
        complete(true)
        #expect(result == true)

        engine.delegate?.finish(player: engine, error: nil)
        #expect(layer.url == next)
    }

    @Test(arguments: [false, true])
    func playDuringEOFSeekKeepsTheTarget(pauseBeforeCompletion: Bool) throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        layer.prepareToPlay()
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        engine.playbackState = .finished
        engine.delegate?.finish(player: engine, error: nil)
        try #require(layer.state == .playedToTheEnd)
        var finishSeek: ((Bool) -> Void)?
        engine.onSeek = { finishSeek = $0 }
        var result: Bool?
        layer.seek(time: 3, autoPlay: false) { result = $0 }
        let complete = try #require(finishSeek)

        layer.play()
        #expect(engine.seeks == [3])
        #expect(engine.plays == 0)
        if pauseBeforeCompletion { layer.pause() }
        complete(true)

        #expect(result == true)
        #expect(engine.currentPlaybackTime == 3)
        #expect(engine.isPlaying == !pauseBeforeCompletion)
        #expect(layer.state == (pauseBeforeCompletion ? .paused : .bufferFinished))
    }

    @Test(arguments: [false, true])
    func failedEOFSeekRestartsForDeferredPlayUnlessPaused(pauseDuringRewind: Bool) throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        layer.prepareToPlay()
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        engine.playbackState = .finished
        engine.delegate?.finish(player: engine, error: nil)
        try #require(layer.state == .playedToTheEnd)
        var finishSeek: ((Bool) -> Void)?
        engine.onSeek = { finishSeek = $0 }
        var result: Bool?
        layer.seek(time: 3, autoPlay: false) { result = $0 }
        let complete = try #require(finishSeek)
        finishSeek = nil
        layer.play()
        #expect(engine.seeks == [3])
        complete(false)

        #expect(result == false)
        #expect(engine.seeks == [3, 0])
        #expect(engine.plays == 0)
        #expect(layer.state == .playedToTheEnd)
        let completeRewind = try #require(finishSeek)
        if pauseDuringRewind { layer.pause() }
        completeRewind(true)
        #expect(engine.isPlaying == !pauseDuringRewind)
        #expect(layer.state == (pauseDuringRewind ? .paused : .bufferFinished))
    }

    @Test(arguments: [false, true])
    func failedEOFRewindRemainsRetryable(pauseDuringRewind: Bool) throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        let playsBeforeEOF = engine.plays
        engine.playbackState = .finished
        engine.delegate?.finish(player: engine, error: nil)

        var finishSeek: ((Bool) -> Void)?
        engine.onSeek = { finishSeek = $0 }
        layer.seek(time: 3, autoPlay: false) { #expect(!$0) }
        let completeSeek = try #require(finishSeek)
        layer.play()
        completeSeek(false)
        #expect(engine.seeks == [3, 0])
        #expect(layer.state == .playedToTheEnd)

        let failRewind = try #require(finishSeek)
        if pauseDuringRewind { layer.pause() }
        failRewind(false)
        #expect(layer.state == (pauseDuringRewind ? .paused : .playedToTheEnd))
        #expect(engine.plays == playsBeforeEOF)

        layer.play()
        #expect(engine.seeks == [3, 0, 0])
        #expect(engine.plays == playsBeforeEOF)
        let finishRewind = try #require(finishSeek)
        finishRewind(true)
        #expect(engine.plays == playsBeforeEOF + 1)
        #expect(layer.state == .bufferFinished)
    }

    @Test func settingCurrentURLAtEOFAutoplaysAfterRewind() throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        let playsBeforeEOF = engine.plays
        engine.playbackState = .finished
        engine.delegate?.finish(player: engine, error: nil)
        var finishRewind: ((Bool) -> Void)?
        engine.onSeek = { finishRewind = $0 }

        layer.set(url: layer.url, options: layer.options)
        #expect(engine.replacements.isEmpty)
        #expect(engine.seeks == [0])
        #expect(engine.plays == playsBeforeEOF)
        #expect(layer.state == .playedToTheEnd)
        let complete = try #require(finishRewind)
        complete(true)
        #expect(engine.plays == playsBeforeEOF + 1)
        #expect(layer.state == .bufferFinished)
    }

    @Test func pauseBeforeFailedEOFSeekPreventsRewind() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        layer.prepareToPlay()
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        engine.playbackState = .finished
        engine.delegate?.finish(player: engine, error: nil)
        try #require(layer.state == .playedToTheEnd)
        var finishSeek: ((Bool) -> Void)?
        engine.onSeek = { finishSeek = $0 }
        var result: Bool?
        layer.seek(time: 3, autoPlay: false) { result = $0 }
        let complete = try #require(finishSeek)

        layer.play()
        layer.pause()
        complete(false)
        #expect(result == false)
        #expect(engine.seeks == [3])
        #expect(engine.plays == 0)
        #expect(layer.state == .paused)
    }

    @Test func remoteStopCancelsQueuedPrepareAndSeek() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        engine.playbackVolume = 0.4
        let box = LayerBox(layer)
        var result: Bool?
        try submitOffMain {
            box.layer.prepareToPlay()
            box.layer.seek(time: 3, autoPlay: false) { result = $0 }
        }

        #expect(layer.handleRemoteStop() == .success)
        try await waitFor("seek cancelled by remote stop") { result != nil }
        #expect(result == false)
        #expect(engine.stopped)
        #expect(engine.preparations == 0)
        #expect(engine.seeks.isEmpty)
        #expect(engine.playbackVolume == 1)
        #expect(layer.state == .initialized)
    }

    @Test(arguments: [TimeInterval.nan, TimeInterval.infinity])
    func nonFiniteSeekDoesNotSupersedeValidSeek(target: TimeInterval) throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        layer.prepareToPlay()
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        var completeSeek: ((Bool) -> Void)?
        engine.onSeek = { completeSeek = $0 }
        var validResult: Bool?
        var invalidResult: Bool?

        layer.seek(time: 7, autoPlay: true) { validResult = $0 }
        layer.seek(time: target, autoPlay: false) { invalidResult = $0 }
        let finishSeek = try #require(completeSeek)
        finishSeek(true)

        #expect(invalidResult == false)
        #expect(validResult == true)
        #expect(engine.seeks == [7])
        #expect(engine.isPlaying)
    }

    // Keep actors quiescent while calls are submitted. A dedicated thread can
    // return even when every Swift Testing worker is running another test.
    private func submitOffMain(_ submit: @escaping () -> Void) throws {
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            submit()
            submitted.signal()
        }
        try #require(submitted.wait(timeout: .now() + 5) == .success)
    }

    @Test func startupSeekAutoplaySupersedesAnOlderQueuedPause() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        layer.prepareToPlay()
        let engine = try #require(layer.player as? RecordingPlayer)
        let box = LayerBox(layer)
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            box.layer.pause()
            submitted.signal()
        }
        try #require(submitted.wait(timeout: .now() + 2) == .success)
        layer.seek(time: 9, autoPlay: true) { _ in }
        try await Task.sleep(for: .milliseconds(100))
        engine.becomeReady()
        #expect(engine.seeks == [9])
        #expect(engine.isPlaying)
    }

    @Test(arguments: [false, true])
    func eofStateDelegateCanRestartOrSeekWithoutAdvancingPlaylist(bySeeking: Bool) async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let next = URL(fileURLWithPath: "/next.mp4")
        layer.set(urls: [layer.url, next], options: layer.options)
        engine.becomeReady()
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        probe.onState = { layer, state in
            guard state == .playedToTheEnd else { return }
            if bySeeking {
                layer.seek(time: 7, autoPlay: true) { #expect($0) }
            } else {
                layer.play()
            }
        }
        let original = layer.url
        layer.finish(player: engine, error: nil)
        #expect(layer.url == original)
        #expect(engine.seeks == [bySeeking ? 7 : 0])
        let ticks = probe.timeUpdates
        try await waitFor("ticks from restarted playback") { probe.timeUpdates > ticks }
    }

    @Test func seekAfterEOFAutoplaysAtTheRequestedTime() throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        layer.finish(player: engine, error: nil)
        var result: Bool?
        layer.seek(time: 7, autoPlay: true) { result = $0 }
        #expect(result == true)
        #expect(engine.seeks == [7])
        #expect(engine.currentPlaybackTime == 7)
        #expect(engine.isPlaying)
    }

    @Test(arguments: [false, true])
    func queuedSeekAppliesTargetWithoutOverridingNewerPause(ready: Bool) async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        if ready { engine.becomeReady() }
        let priorPlays = engine.plays
        let box = LayerBox(layer)
        let submitted = DispatchSemaphore(value: 0)
        var seekResult: Bool?
        Thread.detachNewThread {
            box.layer.seek(time: 9, autoPlay: true) { seekResult = $0 }
            submitted.signal()
        }
        let waitForSubmission = { submitted.wait(timeout: .now() + 2) == .success }
        try #require(waitForSubmission())
        layer.pause()
        try await waitFor("queued seek") { seekResult != nil }
        if !ready { engine.becomeReady() }
        #expect(engine.seeks == [9])
        #expect(engine.plays == priorPlays)
        #expect(engine.playbackState == .paused)
        #expect(seekResult == ready)
    }

    @Test(arguments: [false, true])
    func queuedStopRespectsNewerLifecycleIntent(prepareAgain: Bool) async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        let preparations = engine.preparations
        engine.playbackVolume = 0.4
        let box = LayerBox(layer)
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            box.layer.stop()
            submitted.signal()
        }
        let waitForSubmission = { submitted.wait(timeout: .now() + 2) == .success }
        try #require(waitForSubmission())
        if prepareAgain {
            layer.prepareToPlay()
        } else {
            layer.pause()
        }
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        if prepareAgain {
            #expect(!engine.stopped)
            #expect(engine.preparations == preparations + 1)
            #expect(engine.playbackVolume == 0.4)
            #expect(layer.state == .preparing)
        } else {
            #expect(engine.stopped)
            #expect(engine.playbackVolume == 1)
            #expect(layer.state == .initialized)
        }
    }

    @Test(arguments: [false, true])
    func stopFromEOFDelegatePreventsPlaylistAdvance(stopInStateCallback: Bool) throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let next = URL(fileURLWithPath: "/next.mp4")
        layer.set(urls: [layer.url, next], options: layer.options)
        engine.becomeReady()
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        var stoppedAtEOF = false
        if stopInStateCallback {
            probe.onState = { layer, state in
                guard state == .playedToTheEnd else { return }
                stoppedAtEOF = true
                layer.stop()
            }
        } else {
            probe.onFinish = { layer, error in
                guard error == nil else { return }
                stoppedAtEOF = true
                layer.stop()
            }
        }
        let preparations = engine.preparations
        engine.delegate?.finish(player: engine, error: nil)
        #expect(stoppedAtEOF)
        #expect(layer.state == .initialized)
        #expect(!engine.replacements.contains(next))
        #expect(engine.preparations == preparations)
    }

    @Test func queuedPrepareCannotPublishStateOrOpenAfterStop() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.firstPlayerTypeOverride = KSMEPlayer.self
        let layer = KSPlayerLayer(url: URL(fileURLWithPath: "/unused.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let engine = try #require(layer.player as? KSMEPlayer)
        let box = LayerBox(layer)
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            box.layer.prepareToPlay()
            submitted.signal()
        }
        let waitForSubmission = { submitted.wait(timeout: .now() + 2) == .success }
        try #require(waitForSubmission())
        #expect(layer.state == .initialized)
        layer.stop()
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(layer.state == .initialized)
        #expect(engine.playbackState == .stopped)
        #expect(options.prepareTime == 0)
    }

    @Test(arguments: [false, true])
    func queuedUserPauseWinsOverAutomaticPlayback(completesSeek: Bool) async throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        var completeSeek: ((Bool) -> Void)?
        if completesSeek {
            engine.onSeek = { completeSeek = $0 }
            layer.seek(time: 4, autoPlay: true) { _ in }
            engine.becomeReady()
            try #require(completeSeek != nil)
        }

        let pauseReturned = DispatchSemaphore(value: 0)
        let layerBox = LayerBox(layer)
        Thread.detachNewThread {
            layerBox.layer.pause()
            pauseReturned.signal()
        }
        let waitForPause = { pauseReturned.wait(timeout: .now() + 2) == .success }
        try #require(waitForPause())
        if completesSeek {
            completeSeek?(true)
        } else {
            engine.becomeReady()
        }
        #expect(engine.plays == 0)
        try await waitFor("queued user pause") { layer.state == .paused }
        #expect(engine.playbackState == .paused)
        #expect(!layer.holdsSleepAssertion)
    }

    @Test func pausingDuringLayerSeekPreservesItsSuccessfulResult() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        var completeSeek: ((Bool) -> Void)?
        engine.onSeek = { completeSeek = $0 }

        var result: Bool?
        layer.seek(time: 5.5, autoPlay: true) { result = $0 }
        layer.pause()
        try #require(completeSeek != nil)
        completeSeek?(true)
        #expect(result == true)
        #expect(engine.currentPlaybackTime == 5.5)
        #expect(engine.playbackState == .paused)
        #expect(layer.state == .paused)
    }

    @Test func offMainSeekAndItsCompletionRunOnMain() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        let seekReturned = DispatchSemaphore(value: 0)
        let layerBox = LayerBox(layer)
        let completionOnMain = NSLock()
        var mainThreadResult: Bool?
        engine.onSeek = { completion in
            Thread.detachNewThread { completion(true) }
        }
        Thread.detachNewThread {
            layerBox.layer.seek(time: 5.5, autoPlay: false) { result in
                completionOnMain.withLock { mainThreadResult = result && Thread.isMainThread }
            }
            seekReturned.signal()
        }
        let waitForSeek = { seekReturned.wait(timeout: .now() + 2) == .success }
        try #require(waitForSeek())
        #expect(engine.seeks.isEmpty)
        try await waitFor("seek completion") { completionOnMain.withLock { mainThreadResult != nil } }
        #expect(engine.seeks == [5.5])
        #expect(completionOnMain.withLock { mainThreadResult } == true)
    }

    @Test func offMainRelativeSeekReadsPositionWhenMainHandlesIt() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.becomeReady()
        engine.currentPlaybackTime = 1
        let seekReturned = DispatchSemaphore(value: 0)
        let layerBox = LayerBox(layer)
        Thread.detachNewThread {
            layerBox.layer.seek(relativeBy: 2)
            seekReturned.signal()
        }
        let waitForSeek = { seekReturned.wait(timeout: .now() + 2) == .success }
        try #require(waitForSeek())
        #expect(engine.seeks.isEmpty)
        engine.currentPlaybackTime = 5
        try await waitFor("relative seek") { !engine.seeks.isEmpty }
        #expect(engine.seeks == [7])
    }

    @Test func stopFromTerminalErrorDelegateKeepsLayerInitialized() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        let failure = NSError(domain: "PlaybackTest", code: -1, userInfo: [NSLocalizedDescriptionKey: "HTTP 403"])
        var reportedError: Error?
        probe.onFinish = { layer, error in
            reportedError = error
            layer.stop()
        }
        layer.finish(player: engine, error: failure)
        #expect(reportedError as NSError? === failure)
        #expect(engine.stopped)
        #expect(layer.state == .initialized)
    }

    @Test func stopCompletesTeardownBeforeInitializedDelegateRestartsPlayback() throws {
        let layer = makeLayer(autoplay: false)
        let engine = try #require(layer.player as? RecordingPlayer)
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        defer {
            probe.onState = nil
            layer.stop()
        }
        layer.play()
        engine.becomeReady()
        engine.playbackRate = 1.5
        engine.playbackVolume = 0.5
        try #require(layer.holdsSleepAssertion)

        engine.onPrepare = { [weak engine] in
            engine?.stopped = false
            engine?.becomeReady()
        }
        probe.onState = { layer, state in
            guard state == .initialized else { return }
            #expect(engine.stopped)
            #expect(!layer.holdsSleepAssertion)
            #expect(engine.playbackRate == 1)
            #expect(engine.playbackVolume == 1)
            layer.play()
        }
        layer.stop()

        #expect(engine.preparations == 2)
        #expect(!engine.stopped)
        #expect(engine.isPlaying)
        #expect(layer.state == .bufferFinished)
        #expect(layer.holdsSleepAssertion)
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

    @Test func seekBeforePreparationIsAppliedWhenPausedPlayerBecomesReady() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        layer.seek(time: 4, autoPlay: false) { _ in }
        #expect(engine.preparations == 0)
        #expect(engine.seeks.isEmpty)

        layer.prepareToPlay()
        engine.becomeReady()

        #expect(engine.seeks == [4])
        #expect(engine.currentPlaybackTime == 4)
        #expect(engine.playbackState == .paused)
        #expect(layer.state == .readyToPlay)
    }

    @Test(arguments: [true, false])
    func synchronousStopDuringFallbackInitializationPreventsPreparation(autoplay: Bool) throws {
        let layer = makeLayer(autoplay: true)
        if !autoplay { layer.pause() }
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        var stopCount = 0
        probe.onState = { layer, state in
            guard state == .initialized, layer.player is BackupPlayer else { return }
            stopCount += 1
            layer.stop()
        }

        layer.finish(player: layer.player, error: CocoaError(.fileReadCorruptFile))

        let backup = try #require(layer.player as? BackupPlayer)
        #expect(stopCount == 1)
        #expect(backup.stopped)
        #expect(backup.preparations == 0)
        #expect(layer.state == .initialized)
        #expect(!probe.states.contains(.preparing))
    }

    @Test func synchronousPlayDuringFallbackInitializationPreparesOnce() throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        var playCount = 0
        probe.onState = { layer, state in
            guard state == .initialized, layer.player is BackupPlayer, playCount == 0 else { return }
            playCount += 1
            layer.play()
        }

        layer.finish(player: layer.player, error: CocoaError(.fileReadCorruptFile))

        let backup = try #require(layer.player as? BackupPlayer)
        #expect(playCount == 1)
        #expect(backup.preparations == 1)
        #expect(probe.states.filter { $0 == .preparing }.count == 1)
        backup.becomeReady()
        #expect(backup.isPlaying)
    }

    @Test func synchronousStopDuringFallbackPreparationPreventsEngineOpen() throws {
        let layer = makeLayer(autoplay: true)
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        var stopCount = 0
        probe.onState = { layer, state in
            guard state == .preparing, layer.player is BackupPlayer else { return }
            stopCount += 1
            layer.stop()
        }

        layer.finish(player: layer.player, error: CocoaError(.fileReadCorruptFile))

        let backup = try #require(layer.player as? BackupPlayer)
        #expect(stopCount == 1)
        #expect(backup.stopped)
        #expect(backup.preparations == 0)
        #expect(layer.state == .initialized)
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

    @Test func fallbackPreparesWhilePausedDuringStartup() throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let primary = try #require(layer.player as? RecordingPlayer)
        layer.pause()
        layer.finish(player: primary, error: CocoaError(.fileReadCorruptFile))

        let backup = try #require(layer.player as? BackupPlayer)
        #expect(primary.stopped)
        #expect(backup.preparations == 1)
        #expect(layer.state == .preparing)
        backup.becomeReady()
        #expect(layer.state == .readyToPlay)
        #expect(backup.playbackState == .paused)
        #expect(backup.seeks.isEmpty)
        layer.play()
        #expect(backup.isPlaying)
        #expect(backup.preparations == 1)
    }

    @Test func readyUnseekablePlayerDoesNotQueueSeekOrChangePlaybackIntent() throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let primary = try #require(layer.player as? RecordingPlayer)
        primary.seekable = false
        primary.becomeReady()

        var result: Bool?
        layer.seek(time: 42, autoPlay: false) { result = $0 }
        #expect(result == false)
        #expect(primary.seeks.isEmpty)

        layer.finish(player: primary, error: CocoaError(.fileReadCorruptFile))
        let backup = try #require(layer.player as? BackupPlayer)
        backup.becomeReady()
        #expect(backup.seeks.isEmpty)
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
        let window = PlaybackTestWindow(contentRect: .zero, styleMask: [.titled, .miniaturizable], backing: .buffered, defer: true)
        let unrelatedWindow = PlaybackTestWindow(contentRect: .zero, styleMask: [.titled], backing: .buffered, defer: true)
        layer.setPlaybackWindow(window)
        layer.play()
        try #require(layer.holdsSleepAssertion)

        let center = NotificationCenter.default
        center.post(name: NSWindow.didMiniaturizeNotification, object: unrelatedWindow)
        #expect(layer.holdsSleepAssertion)
        window.testIsMiniaturized = true
        center.post(name: NSWindow.didMiniaturizeNotification, object: window)
        #expect(!layer.holdsSleepAssertion)
        layer.play()
        #expect(!layer.holdsSleepAssertion)
        window.testIsMiniaturized = false
        center.post(name: NSWindow.didDeminiaturizeNotification, object: window)
        #expect(layer.holdsSleepAssertion)
        layer.pause()
        #expect(!layer.holdsSleepAssertion)
        layer.play()
        #expect(layer.holdsSleepAssertion)
        center.post(name: NSWindow.willCloseNotification, object: window)
        #expect(!layer.holdsSleepAssertion)
    }

    @Test func hostManagedDisplaySleepSkipsLayerAssertionEvenInPictureInPicture() {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        layer.managesDisplaySleep = false
        layer.play()
        layer.isPictureInPictureActive = true
        #expect(!layer.holdsSleepAssertion)
    }

    @Test func screenLockAndAppHideReleaseDisplaySleepAssertion() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let window = PlaybackTestWindow(contentRect: .zero, styleMask: [.titled, .miniaturizable], backing: .buffered, defer: true)
        layer.setPlaybackWindow(window)
        layer.play()
        try #require(layer.holdsSleepAssertion)

        // Hiding the app releases display sleep while not in PiP.
        layer.setAppHiddenForDisplaySleep(true)
        #expect(!layer.holdsSleepAssertion)
        // Floating PiP remains visible when the app is hidden.
        layer.isPictureInPictureActive = true
        #expect(layer.holdsSleepAssertion)
        // Locking the screen releases display sleep even during PiP.
        layer.setScreenLockedForDisplaySleep(true)
        #expect(!layer.holdsSleepAssertion)
        layer.setScreenLockedForDisplaySleep(false)
        #expect(layer.holdsSleepAssertion)
        layer.isPictureInPictureActive = false
        #expect(!layer.holdsSleepAssertion)
        layer.setAppHiddenForDisplaySleep(false)
        #expect(layer.holdsSleepAssertion)
    }

    @Test func pictureInPictureKeepsDisplayAwakeWhenPlaybackWindowIsMinimized() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let window = PlaybackTestWindow(contentRect: .zero, styleMask: [.titled, .miniaturizable], backing: .buffered, defer: true)
        layer.setPlaybackWindow(window)
        layer.play()
        try #require(layer.holdsSleepAssertion)
        layer.isPictureInPictureActive = true
        window.testIsMiniaturized = true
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

        // Queue both commands while main is busy. Only the last command
        // should reach the engine or restart the timer.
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

        // Keep main busy until the off-main pause has returned so a newer
        // main-thread play takes precedence before the queue drains.
        let layerBox = LayerBox(layer)
        let paused = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            layerBox.layer.pause()
            paused.signal()
        }
        try #require(paused.wait(timeout: .now() + 20) == .success)

        // The newer play reaches the engine and restarts its timer inline.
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

        // The new play takes precedence before the deferred stop can run.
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

final class LayerBox: @unchecked Sendable {
    let layer: KSPlayerLayer

    init(_ layer: KSPlayerLayer) {
        self.layer = layer
    }
}
