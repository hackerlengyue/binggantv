// Codex Review #16 (2 P2 + 1 P3) — red->green regression tests.
//
// 1. `replace` and the `prepareToPlay` that depends on it must be ordered on
//    main: an off-main replacement followed by a main-thread prepare must still
//    ready the replacement, and a newer main-thread replacement must discard
//    the older queued one.
// 2. `options.startPlayTime` on a two-segment HLS playlist with a
//    `#EXT-X-DISCONTINUITY` timestamp reset must land inside the second
//    segment and produce video (and trimmed audio) frames, synced or not.
// 3. A queued `Next` followed by `Pause` must leave the real FFmpeg engine
//    `.paused` (matching the layer), from main or from a background thread.
import AVFoundation
import Network
import Testing
@testable import KSPlayer

private func review16Fixture(_ name: String) -> URL {
    URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
}

/// `Thread.detachNewThread` needs a sendable capture in Swift 6 mode.
private final class EngineBox: @unchecked Sendable {
    let engine: any MediaPlayerProtocol

    init(_ engine: any MediaPlayerProtocol) {
        self.engine = engine
    }
}

@MainActor
@Suite(.mediaFixture)
struct Review16ReplacementOrderingTests {
    enum EngineKind: String, CaseIterable, Sendable {
        case avPlayer
        case ffmpeg
    }

    private func makeOptions() -> KSOptions {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.hardwareDecode = false
        return options
    }

    private func makeEngine(_ kind: EngineKind, url: URL, options: KSOptions) -> any MediaPlayerProtocol {
        switch kind {
        case .avPlayer: KSAVPlayer(url: url, options: options)
        case .ffmpeg: KSMEPlayer(url: url, options: options)
        }
    }

    /// Submits from a worker and holds main until the submission was made, so
    /// the queued replacement cannot drain before the next main-thread call.
    private func submitOffMain(_ action: @escaping @Sendable () -> Void) throws {
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            action()
            submitted.signal()
        }
        try #require(submitted.wait(timeout: .now() + 5) == .success, "off-main submission")
    }

    /// (a) A replacement queued from a worker, then `prepareToPlay()` on main
    /// before the queue drains, must prepare the replacement and become ready.
    @Test(arguments: EngineKind.allCases)
    func offMainReplaceThenMainPrepareBecomesReady(_ kind: EngineKind) async throws {
        let options = makeOptions()
        let replacement = review16Fixture("long-gop-video-only.mp4")
        let engine = makeEngine(kind, url: review16Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        let box = EngineBox(engine)

        try submitOffMain { box.engine.replace(url: replacement, options: options) }
        engine.prepareToPlay()

        try await eventually("queued replacement prepared after prepareToPlay") {
            engine.isReadyToPlay && abs(engine.duration - 6) < 0.25
        }
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 6) < 0.25)
    }

    /// (b) A main-thread `replace(C)` supersedes and discards an older queued
    /// off-main `replace(B)`; preparing afterwards opens C, never B.
    @Test(arguments: EngineKind.allCases)
    func mainReplaceDiscardsQueuedOffMainReplace(_ kind: EngineKind) async throws {
        let options = makeOptions()
        let superseded = review16Fixture("long-gop-video-only.mp4")
        let latest = review16Fixture("long-gop-av.mp4")
        let engine = makeEngine(kind, url: review16Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        let box = EngineBox(engine)

        try submitOffMain { box.engine.replace(url: superseded, options: options) }
        engine.replace(url: latest, options: options)
        engine.prepareToPlay()

        try await eventually("latest replacement prepared") {
            engine.isReadyToPlay && abs(engine.duration - 8) < 0.25
        }
        // Let a superseded replacement task drain; it must not reopen the
        // older asset or tear the prepared one down.
        try await Task.sleep(for: .milliseconds(300))
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 8) < 0.25)
    }

    /// (b) A prepare queued behind `replace(B)` must follow a later
    /// `replace(C)` instead of preparing the superseded asset.
    @Test(arguments: EngineKind.allCases)
    func prepareBehindQueuedReplaceFollowsSupersedingReplace(_ kind: EngineKind) async throws {
        let options = makeOptions()
        let superseded = review16Fixture("long-gop-video-only.mp4")
        let latest = review16Fixture("long-gop-av.mp4")
        let engine = makeEngine(kind, url: review16Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        let box = EngineBox(engine)

        try submitOffMain { box.engine.replace(url: superseded, options: options) }
        engine.prepareToPlay()
        engine.replace(url: latest, options: options)

        try await eventually("superseding replacement prepared") {
            engine.isReadyToPlay && abs(engine.duration - 8) < 0.25
        }
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 8) < 0.25)
    }
}

@MainActor
@Suite(.mediaFixture)
struct Review16QueuedNextPauseTests {
    /// A queued `Next` followed by `Pause` (main or background) must leave the
    /// real FFmpeg engine `.paused`, not `.stopped`, once the layer reports the
    /// replacement `.paused`.
    @Test(arguments: [true, false])
    func queuedNextThenPauseLeavesFFmpegEnginePaused(pauseOnMain: Bool) async throws {
        let options = KSOptions()
        options.firstPlayerTypeOverride = KSMEPlayer.self
        options.secondPlayerTypeOverride = KSMEPlayer.self
        options.disableFallbackPlayer = true
        options.hardwareDecode = false
        options.registerRemoteControll = false
        let first = review16Fixture("long-gop-av.mp4")
        let second = review16Fixture("long-gop-video-only.mp4")
        let layer = KSPlayerLayer(url: first, isAutoPlay: false, options: options)
        defer { layer.stop() }
        let engine = try #require(layer.player as? KSMEPlayer)
        layer.set(urls: [first, second], options: options)
        layer.play()
        try await eventually("first item playing") { engine.isReadyToPlay && engine.isPlaying }

        let box = LayerBox(layer)
        // Queue Next from a worker and hold main until it is submitted, so the
        // playlist command drains after the Pause below.
        let navigated = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            box.layer.navigatePlaylist(by: 1)
            navigated.signal()
        }
        try #require(navigated.wait(timeout: .now() + 5) == .success, "off-main playlist navigation")
        if pauseOnMain {
            layer.pause()
        } else {
            let paused = DispatchSemaphore(value: 0)
            Thread.detachNewThread {
                box.layer.pause()
                paused.signal()
            }
            try #require(paused.wait(timeout: .now() + 5) == .success, "off-main pause")
        }

        try await eventually("replacement selected while paused") {
            layer.url == second && layer.state == .paused
        }
        #expect(engine.playbackState == .paused)
        #expect(!engine.isPlaying)
    }
}

// MARK: - HLS startPlayTime resume

/// A minimal loopback HTTP server, matching the two-segment HLS fixture used by
/// `PlaybackCorrectnessTests` (7 s + 7 s with `#EXT-X-DISCONTINUITY`).
private final class Review16HTTPFixture {
    struct Response {
        let status: Int
        var type = "text/plain"
        var body = Data()
    }

    private let queue = DispatchQueue(label: "Review16HTTPFixture")
    private let listener: NWListener
    private let respond: (String) -> Response

    init(respond: @escaping (String) -> Response) throws {
        self.respond = respond
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        listener = try NWListener(using: parameters)
        listener.newConnectionHandler = { [weak self] connection in
            guard let self else { connection.cancel(); return }
            connection.start(queue: self.queue)
            self.receive(connection, buffered: Data())
        }
        listener.start(queue: queue)
    }

    deinit { listener.cancel() }

    func stop() { listener.cancel() }

    @MainActor
    func url(_ path: String) async throws -> URL {
        try await eventually { (listener.port?.rawValue ?? 0) > 0 }
        let port = try #require(listener.port)
        return try #require(URL(string: "http://127.0.0.1:\(port.rawValue)\(path)"))
    }

    private func receive(_ connection: NWConnection, buffered: Data) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 8192) { [weak self] data, _, done, error in
            guard let self, let data, error == nil else { connection.cancel(); return }
            let request = buffered + data
            let headers = String(decoding: request, as: UTF8.self)
            guard headers.contains("\r\n\r\n") else {
                if done || request.count > 16384 {
                    connection.cancel()
                } else {
                    self.receive(connection, buffered: request)
                }
                return
            }
            let startLine = headers.components(separatedBy: "\r\n")[0].split(separator: " ")
            guard startLine.count >= 2 else { connection.cancel(); return }
            let response = self.respond(String(startLine[1]))
            let head = "HTTP/1.1 \(response.status) Fixture\r\nContent-Type: \(response.type)\r\nContent-Length: \(response.body.count)\r\nConnection: close\r\n\r\n"
            let body = startLine[0] == "HEAD" ? Data() : response.body
            connection.send(content: Data(head.utf8) + body, completion: .contentProcessed { _ in connection.cancel() })
        }
    }
}

private final class Review16BufferOptions: KSOptions {
    override func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive _: Bool) -> UInt8 { 128 }
    override func audioFrameMaxCount(fps _: Float, channelCount _: Int) -> UInt8 { 128 }
}

private final class Review16SourceProbe: MEPlayerDelegate {
    private let lock = NSLock()
    private var finished = false
    private var failure: NSError?

    var isFinished: Bool { lock.withLock { finished } }
    var error: NSError? { lock.withLock { failure } }

    func sourceDidOpened(_: MEPlayerItem) {}
    func sourceDidFinished(_: MEPlayerItem) { lock.withLock { finished = true } }
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { lock.withLock { failure = error } }
    func sourceDidChange(_: MEPlayerItem, loadingState _: LoadingState) {}
    func sourceDidChange(oldBitRate _: Int64, newBitrate _: Int64) {}
}

@MainActor
@Suite(.mediaFixture)
struct Review16HLSStartTimeResumeTests {
    private func makeTimestampResetPlaylist() throws -> Review16HTTPFixture {
        // Each seven-second segment starts with the same PTS and contains
        // B-frames, so the second segment resets the container timeline.
        let firstSegment = try Data(contentsOf: review16Fixture("pts-reset-av-first.ts"))
        let secondSegment = try Data(contentsOf: review16Fixture("pts-reset-av-second.ts"))
        let playlist = """
        #EXTM3U
        #EXT-X-TARGETDURATION:7
        #EXTINF:7,
        first.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7,
        second.ts
        #EXT-X-ENDLIST

        """
        return try Review16HTTPFixture { path in
            if path == "/vod.m3u8" {
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(playlist.utf8))
            }
            switch path {
            case "/first.ts": return .init(status: 200, type: "video/mp2t", body: firstSegment)
            case "/second.ts": return .init(status: 200, type: "video/mp2t", body: secondSegment)
            default: return .init(status: 404)
            }
        }
    }

    /// `startPlayTime = 10` on the 7 s + 7 s reset fixture must land inside
    /// the second segment (the container start is 1.536 s, so the target is
    /// 11.536 s) and produce video plus trimmed audio in both decode modes.
    @Test(arguments: [false, true])
    func startPlayTimeCrossesAnHLSTimestampReset(syncDecode: Bool) async throws {
        let server = try makeTimestampResetPlaylist()
        defer { server.stop() }
        let options = Review16BufferOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecode
        options.syncDecodeAudio = syncDecode
        options.startPlayTime = 10
        let item = MEPlayerItem(url: try await server.url("/vod.m3u8"), options: options)
        let probe = Review16SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()

        var videoPresentations = [TimeInterval]()
        var audioPresentations = [TimeInterval]()
        try await eventually("HLS startPlayTime resume drains") {
            while let frame = item.getVideoOutputRender(force: true) {
                videoPresentations.append(frame.presentationTime.seconds)
            }
            while let frame = item.getAudioOutputRender() {
                audioPresentations.append(frame.presentationTime.seconds)
            }
            return probe.isFinished || probe.error != nil
        }
        #expect(probe.error == nil)

        // The regression: the initial seek used to reach EOF with no frame.
        try #require(!videoPresentations.isEmpty, "startPlayTime produced no video frame")
        #expect(videoPresentations.allSatisfy { $0 >= 11.5 })
        #expect(videoPresentations.allSatisfy { $0 < 15.6 })
        #expect(videoPresentations == videoPresentations.sorted())

        try #require(!audioPresentations.isEmpty, "startPlayTime produced no audio frame")
        let firstAudio = try #require(audioPresentations.first)
        #expect(firstAudio >= 11.5)
        #expect(firstAudio < 11.6)
        #expect(audioPresentations.allSatisfy { $0 < 15.6 })
        #expect(audioPresentations == audioPresentations.sorted())
    }
}
