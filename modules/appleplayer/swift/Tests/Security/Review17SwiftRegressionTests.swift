// Codex Review #17 (4 P2) — red->green regression tests.
//
// 1. A replacement queued from a worker before `shutdown()` must be retired
//    with the shutdown, so the `prepareToPlay()` that follows is not stranded
//    waiting for a replacement that will never apply.
// 2. A replacement id and its restart lifecycle token are reserved in one
//    synchronized step, so the newest replacement always owns the winning
//    restart even when restarts submit out of order.
// 3. A delegate callback that issues `replace(C)` + `prepareToPlay()` while
//    `replace(B)` is mutating the engine must run after B's step and leave C
//    installed, prepared and ready in both engines.
// 4. `startPlayTime` must land inside a forward `#EXT-X-DISCONTINUITY`
//    segment (7 s -> 20 s timestamps), not at the segment start.
import AVFoundation
import Network
import Testing
@testable import KSPlayer

private func review17Fixture(_ name: String) -> URL {
    URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
}

/// Waits for an off-main submission from a synchronous helper: `wait` is
/// unavailable directly inside an async test.
private func review17Wait(_ semaphore: DispatchSemaphore, _ comment: Comment) throws {
    try #require(semaphore.wait(timeout: .now() + 5) == .success, comment)
}

/// `Thread.detachNewThread` needs a sendable capture in Swift 6 mode.
private final class Review17EngineBox: @unchecked Sendable {
    let engine: any MediaPlayerProtocol

    init(_ engine: any MediaPlayerProtocol) {
        self.engine = engine
    }
}

@MainActor
@Suite(.mediaFixture)
struct Review17ReplacementRegressionTests {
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
    /// the queued main-thread work cannot drain before the next main call.
    private func submitOffMain(_ action: @escaping @Sendable () -> Void) throws {
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            action()
            submitted.signal()
        }
        try #require(submitted.wait(timeout: .now() + 5) == .success, "off-main submission")
    }

    /// A worker replacement queued before `shutdown()` is retired with it; the
    /// shutdown retires its replacement entry too, so the following prepare
    /// runs instead of waiting forever for the canceled replacement.
    @Test func shutdownRetiresQueuedReplacementAndPrepareStillRuns() async throws {
        let options = makeOptions()
        // silent.mp4 is 3 s; the queued replacement is 8 s, so the prepared
        // asset identifies which source actually opened.
        let engine = KSMEPlayer(url: review17Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        let replacement = review17Fixture("long-gop-av.mp4")
        let box = Review17EngineBox(engine)

        try submitOffMain { box.engine.replace(url: replacement, options: options) }
        engine.shutdown()
        engine.prepareToPlay()

        try await eventually("prepare after shutdown is not stranded") {
            engine.isReadyToPlay && abs(engine.duration - 3) < 0.25
        }
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 3) < 0.25)

        // Let the retired replacement's queued action drain: it must not
        // reopen the replacement after the prepare installed the original.
        try await Task.sleep(for: .milliseconds(300))
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 3) < 0.25)
    }

    /// A delegate callback that issues `replace(C)` + `prepareToPlay()` while
    /// `replace(B)` is tearing the engine down must run after B's step. The
    /// newest asset then ends up installed, prepared and ready.
    @Test(arguments: EngineKind.allCases)
    func reentrantReplaceDuringReplacementInstallsNewestAsset(_ kind: EngineKind) async throws {
        let options = makeOptions()
        let engine = makeEngine(kind, url: review17Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        // B is 8 s; the reentrant C is 6 s.
        let delegate = Review17ReentrantReplaceDelegate(
            replacement: review17Fixture("long-gop-video-only.mp4"),
            options: options
        )
        engine.delegate = delegate

        engine.replace(url: review17Fixture("long-gop-av.mp4"), options: options)
        engine.prepareToPlay()

        try await eventually("reentrant replacement installed and prepared") {
            engine.isReadyToPlay && abs(engine.duration - 6) < 0.25
        }
        #expect(delegate.reentered)
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 6) < 0.25)

        // Let a superseded replacement drain; the newest asset must stay.
        try await Task.sleep(for: .milliseconds(300))
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 6) < 0.25)
    }
}

/// Replaces the source and prepares from inside `changeLoadState`, exactly
/// when the outer replacement reports `.stopped`.
@MainActor
private final class Review17ReentrantReplaceDelegate: MediaPlayerDelegate {
    private let replacement: URL
    private let options: KSOptions
    private(set) var reentered = false

    init(replacement: URL, options: KSOptions) {
        self.replacement = replacement
        self.options = options
    }

    func readyToPlay(player _: some MediaPlayerProtocol) {}

    func changeLoadState(player: some MediaPlayerProtocol) {
        guard !reentered, player.playbackState == .stopped else { return }
        reentered = true
        player.replace(url: replacement, options: options)
        player.prepareToPlay()
    }

    func changeBuffering(player _: some MediaPlayerProtocol, progress _: Int) {}

    func playBack(player _: some MediaPlayerProtocol, loopCount _: Int) {}

    func finish(player _: some MediaPlayerProtocol, error _: Error?) {}
}

/// The replacement id and its restart lifecycle token must be reserved
/// together; the newest replacement submits its restart first here, and the
/// older one submits later — the interleaving that used to invalidate the
/// newer replacement and leave neither asset installed.
private final class Review17ApplyLog: @unchecked Sendable {
    private let lock = NSLock()
    private var storage = [UInt64]()

    var values: [UInt64] { lock.withLock { storage } }
    func append(_ id: UInt64) { lock.withLock { storage.append(id) } }
}

@MainActor
@Suite struct Review17ReplacementSubmissionTests {
    /// A reserves its id, B reserves a newer one, B submits its restart, and
    /// only then A submits its own restart — all before main can drain either.
    /// The newer replacement must win; the older restart submitted last must
    /// not invalidate it.
    @Test func olderReplacementSubmittedLastCannotInvalidateTheNewerRestart() async throws {
        let intent = PlaybackIntentSequence()
        let sequencer = ReplacementSequencer()
        let older = intent.reserveReplacement(sequencer)
        let newer = intent.reserveReplacement(sequencer)
        #expect(older.replacement < newer.replacement)
        let applied = Review17ApplyLog()

        let submitted = DispatchSemaphore(value: 0)
        let intentBox = Review17IntentBox(intent, sequencer, applied)
        let olderID = older.replacement
        let newerID = newer.replacement
        Thread.detachNewThread {
            // Main is held by the semaphore below, so both applies queue
            // behind these submissions instead of running between them.
            intentBox.submit(newer, id: newerID)
            intentBox.submit(older, id: olderID)
            submitted.signal()
        }
        // Wait from a synchronous helper: `DispatchSemaphore.wait` is
        // unavailable directly inside an async test.
        try review17Wait(submitted, "off-main restart submissions")

        try await eventually("main drains both restarts") { !applied.values.isEmpty }
        #expect(applied.values == [newerID])
    }
}

/// Keeps the submission order under the test's control across threads.
private final class Review17IntentBox: @unchecked Sendable {
    private let intent: PlaybackIntentSequence
    private let sequencer: ReplacementSequencer
    private let applied: Review17ApplyLog

    init(_ intent: PlaybackIntentSequence, _ sequencer: ReplacementSequencer, _ applied: Review17ApplyLog) {
        self.intent = intent
        self.sequencer = sequencer
        self.applied = applied
    }

    func submit(_ reservation: PlaybackIntentSequence.ReplacementReservation, id: UInt64) {
        intent.submitReplacement(reservation) { [sequencer, applied] _ in
            guard sequencer.shouldApplyReplacement(id) else { return }
            applied.append(id)
        }
    }
}

// MARK: - HLS startPlayTime resume across a forward discontinuity

/// A minimal loopback HTTP server for the 7 s + 7 s HLS fixture whose second
/// segment's timestamps jump forward to 20 s.
private final class Review17HTTPFixture {
    struct Response {
        let status: Int
        var type = "text/plain"
        var body = Data()
    }

    private let queue = DispatchQueue(label: "Review17HTTPFixture")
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

private final class Review17BufferOptions: KSOptions {
    override func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive _: Bool) -> UInt8 { 128 }
    override func audioFrameMaxCount(fps _: Float, channelCount _: Int) -> UInt8 { 128 }
}

private final class Review17SourceProbe: MEPlayerDelegate {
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
struct Review17HLSForwardDiscontinuityTests {
    private func makeForwardJumpPlaylist() throws -> Review17HTTPFixture {
        // The first segment starts at 1.536 s. The second is the same media
        // shifted to 20 s, so its PTS jump forward across the discontinuity
        // instead of resetting backward.
        let firstSegment = try Data(contentsOf: review17Fixture("pts-reset-av-first.ts"))
        let secondSegment = try Data(contentsOf: review17Fixture("pts-forward-av-second.ts"))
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
        return try Review17HTTPFixture { path in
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

    /// `startPlayTime = 10` must land inside the forward-jump segment. The
    /// container start is 1.536 s, so the target is 11.536 s on the playlist
    /// timeline, i.e. 23 s of raw segment PTS — never the segment's 20 s start.
    @Test(arguments: [false, true])
    func startPlayTimeCrossesAForwardHLSTimestampJump(syncDecode: Bool) async throws {
        let server = try makeForwardJumpPlaylist()
        defer { server.stop() }
        let options = Review17BufferOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecode
        options.syncDecodeAudio = syncDecode
        options.startPlayTime = 10
        let item = MEPlayerItem(url: try await server.url("/vod.m3u8"), options: options)
        let probe = Review17SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()

        var videoPresentations = [TimeInterval]()
        var videoRawTimes = [TimeInterval]()
        var audioPresentations = [TimeInterval]()
        var audioRawTimes = [TimeInterval]()
        try await eventually("HLS startPlayTime resume drains") {
            while let frame = item.getVideoOutputRender(force: true) {
                videoPresentations.append(frame.presentationTime.seconds)
                videoRawTimes.append(frame.seconds)
            }
            while let frame = item.getAudioOutputRender() {
                audioPresentations.append(frame.presentationTime.seconds)
                audioRawTimes.append(frame.seconds)
            }
            return probe.isFinished || probe.error != nil
        }
        #expect(probe.error == nil)

        // The regression: the forward jump kept the raw epoch, so playback
        // began at the 20 s segment start instead of the 23 s resume target.
        try #require(!videoPresentations.isEmpty, "startPlayTime produced no video frame")
        let firstVideoPresentation = try #require(videoPresentations.first)
        let firstVideoRaw = try #require(videoRawTimes.first)
        #expect(firstVideoPresentation >= 11.5)
        #expect(firstVideoPresentation < 11.8)
        #expect(firstVideoRaw >= 23)
        #expect(firstVideoRaw < 23.5)
        #expect(videoPresentations.allSatisfy { $0 < 15.6 })
        #expect(videoPresentations == videoPresentations.sorted())

        try #require(!audioPresentations.isEmpty, "startPlayTime produced no audio frame")
        let firstAudioPresentation = try #require(audioPresentations.first)
        let firstAudioRaw = try #require(audioRawTimes.first)
        #expect(firstAudioPresentation >= 11.5)
        #expect(firstAudioPresentation < 11.6)
        #expect(firstAudioRaw >= 23)
        #expect(audioPresentations.allSatisfy { $0 < 15.6 })
        #expect(audioPresentations == audioPresentations.sorted())
    }
}
