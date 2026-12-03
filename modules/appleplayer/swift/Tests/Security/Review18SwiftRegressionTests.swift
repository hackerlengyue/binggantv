// Codex Review #18 (2 P2) — red->green regression tests.
//
// 1. A reentrant replacement submitted from a synchronous `.stopped` delegate
//    callback is older than a replacement a worker submits before that
//    callback returns. The older reentrant replacement must become a no-op so
//    the newer worker source wins in both engines.
// 2. A forward `#EXT-X-DISCONTINUITY` jump must be anchored for normal initial
//    playback (`startPlayTime == 0`) and when resuming through a one-variant
//    HLS master playlist, in both sync and async decode modes.
import AVFoundation
import Network
import Testing
@testable import KSPlayer

private func review18Fixture(_ name: String) -> URL {
    URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
}

/// A worker submission the delegate makes while the engine is still mutating.
/// The semaphore proves the submission returned before the callback resumes.
private final class Review18EngineBox: @unchecked Sendable {
    let engine: any MediaPlayerProtocol

    init(_ engine: any MediaPlayerProtocol) {
        self.engine = engine
    }
}

private final class Review18WorkerSubmitter: @unchecked Sendable {
    private let box: Review18EngineBox
    private let url: URL
    private let options: KSOptions

    init(engine: any MediaPlayerProtocol, url: URL, options: KSOptions) {
        box = Review18EngineBox(engine)
        self.url = url
        self.options = options
    }

    /// Submits from a worker and returns only after that submission returned.
    func submitAndWait() {
        let submitted = DispatchSemaphore(value: 0)
        let box = box
        let url = url
        let options = options
        Thread.detachNewThread {
            box.engine.replace(url: url, options: options)
            submitted.signal()
        }
        _ = submitted.wait(timeout: .now() + 5)
    }
}

@MainActor
@Suite(.mediaFixture)
struct Review18ReentrantReplacementOrderTests {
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

    /// While the 8 s replacement is mutating the engine, the `.stopped`
    /// callback reentrantly requests 6 s and then waits for a worker to submit
    /// 3 s. The older 6 s request must not override the newer 3 s source.
    @Test(arguments: EngineKind.allCases)
    func deferredOlderReplacementCannotOverrideNewerWorkerSubmission(_ kind: EngineKind) async throws {
        let options = makeOptions()
        let engine = makeEngine(kind, url: review18Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        let delegate = Review18ReentrantReplaceDelegate(
            reentrant: review18Fixture("long-gop-video-only.mp4"),
            workerURL: review18Fixture("silent.mp4"),
            engine: engine,
            options: options
        )
        engine.delegate = delegate

        // The reentrant callback fires inside this replacement.
        engine.replace(url: review18Fixture("long-gop-av.mp4"), options: options)

        try await eventually("newer worker replacement installed and prepared") {
            engine.isReadyToPlay && abs(engine.duration - 3) < 0.25
        }
        #expect(delegate.reentered)
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 3) < 0.25)

        // Let the superseded reentrant replacement drain; 3 s must stay.
        try await Task.sleep(for: .milliseconds(300))
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 3) < 0.25)
    }
}

/// Replaces the source with the older fixture from inside `changeLoadState`,
/// exactly when the outer replacement reports `.stopped`, then submits the
/// newer fixture from a worker before returning.
@MainActor
private final class Review18ReentrantReplaceDelegate: MediaPlayerDelegate {
    private let reentrant: URL
    private let options: KSOptions
    private let worker: Review18WorkerSubmitter
    private(set) var reentered = false

    init(reentrant: URL, workerURL: URL, engine: any MediaPlayerProtocol, options: KSOptions) {
        self.reentrant = reentrant
        self.options = options
        worker = Review18WorkerSubmitter(engine: engine, url: workerURL, options: options)
    }

    func readyToPlay(player _: some MediaPlayerProtocol) {}

    func changeLoadState(player: some MediaPlayerProtocol) {
        guard !reentered, player.playbackState == .stopped else { return }
        reentered = true
        player.replace(url: reentrant, options: options)
        worker.submitAndWait()
        player.prepareToPlay()
    }

    func changeBuffering(player _: some MediaPlayerProtocol, progress _: Int) {}

    func playBack(player _: some MediaPlayerProtocol, loopCount _: Int) {}

    func finish(player _: some MediaPlayerProtocol, error _: Error?) {}
}

// MARK: - HLS forward discontinuity anchoring

/// A minimal loopback HTTP server for the 7 s + 7 s HLS fixture whose second
/// segment's timestamps jump forward to 20 s.
private final class Review18HTTPFixture {
    struct Response {
        let status: Int
        var type = "text/plain"
        var body = Data()
    }

    private let queue = DispatchQueue(label: "Review18HTTPFixture")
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

private final class Review18BufferOptions: KSOptions {
    override func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive _: Bool) -> UInt8 { 128 }
    override func audioFrameMaxCount(fps _: Float, channelCount _: Int) -> UInt8 { 128 }
}

private final class Review18SourceProbe: MEPlayerDelegate {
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
struct Review18HLSForwardDiscontinuityTests {
    private struct RenderedFrames {
        var videoPresentations = [TimeInterval]()
        var videoRawTimes = [TimeInterval]()
        var audioPresentations = [TimeInterval]()
        var audioRawTimes = [TimeInterval]()
        var error: NSError?
    }

    private func makeServer() throws -> Review18HTTPFixture {
        // The first segment starts at 1.536 s. The second is the same media
        // shifted to 20 s, so its PTS jump forward across the discontinuity
        // instead of resetting backward. The master playlist wraps the media
        // playlist as its only variant, the way a resume through a master
        // playlist resolves the selected media playlist.
        let firstSegment = try Data(contentsOf: review18Fixture("pts-reset-av-first.ts"))
        let secondSegment = try Data(contentsOf: review18Fixture("pts-forward-av-second.ts"))
        let mediaPlaylist = """
        #EXTM3U
        #EXT-X-TARGETDURATION:7
        #EXTINF:7,
        first.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7,
        second.ts
        #EXT-X-ENDLIST

        """
        let masterPlaylist = """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=1280000,CODECS="avc1.64001e,mp4a.40.2"
        vod.m3u8

        """
        return try Review18HTTPFixture { path in
            switch path {
            case "/vod.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(mediaPlaylist.utf8))
            case "/master.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(masterPlaylist.utf8))
            case "/first.ts": return .init(status: 200, type: "video/mp2t", body: firstSegment)
            case "/second.ts": return .init(status: 200, type: "video/mp2t", body: secondSegment)
            default: return .init(status: 404)
            }
        }
    }

    private func render(_ url: URL, startPlayTime: TimeInterval, syncDecode: Bool) async throws -> RenderedFrames {
        let options = Review18BufferOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecode
        options.syncDecodeAudio = syncDecode
        options.startPlayTime = startPlayTime
        let item = MEPlayerItem(url: url, options: options)
        let probe = Review18SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()

        var frames = RenderedFrames()
        try await eventually("HLS playback drains") {
            while let frame = item.getVideoOutputRender(force: true) {
                frames.videoPresentations.append(frame.presentationTime.seconds)
                frames.videoRawTimes.append(frame.seconds)
            }
            while let frame = item.getAudioOutputRender() {
                frames.audioPresentations.append(frame.presentationTime.seconds)
                frames.audioRawTimes.append(frame.seconds)
            }
            return probe.isFinished || probe.error != nil
        }
        frames.error = probe.error
        return frames
    }

    /// `startPlayTime = 0` must anchor the forward jump at its playlist
    /// position (~8.5 s) instead of leaving the second segment at its raw
    /// 20 s timestamps.
    @Test(arguments: [false, true])
    func normalPlaybackAnchorsAForwardHLSTimestampJump(syncDecode: Bool) async throws {
        let server = try makeServer()
        defer { server.stop() }

        let frames = try await render(try await server.url("/vod.m3u8"), startPlayTime: 0, syncDecode: syncDecode)
        #expect(frames.error == nil)

        try #require(!frames.videoPresentations.isEmpty, "normal playback produced no video frame")
        let firstVideoAfterJump = try #require(zip(frames.videoRawTimes, frames.videoPresentations).first { $0.0 >= 19.9 })
        #expect(firstVideoAfterJump.1 >= 8.4)
        #expect(firstVideoAfterJump.1 < 8.8)
        #expect(frames.videoPresentations.allSatisfy { $0 < 16 })
        #expect(frames.videoPresentations == frames.videoPresentations.sorted())

        try #require(!frames.audioPresentations.isEmpty, "normal playback produced no audio frame")
        let firstAudioAfterJump = try #require(zip(frames.audioRawTimes, frames.audioPresentations).first { $0.0 >= 19.9 })
        #expect(firstAudioAfterJump.1 >= 8.4)
        #expect(firstAudioAfterJump.1 < 8.8)
        #expect(frames.audioPresentations.allSatisfy { $0 < 16 })
        #expect(frames.audioPresentations == frames.audioPresentations.sorted())
    }

    /// `startPlayTime = 10` through a one-variant master playlist must resolve
    /// the selected media playlist's discontinuity schedule and land inside the
    /// forward-jump segment (~11.5 s of presentation time, ~23 s of raw PTS).
    @Test(arguments: [false, true])
    func masterPlaylistResumeAnchorsAForwardHLSTimestampJump(syncDecode: Bool) async throws {
        let server = try makeServer()
        defer { server.stop() }

        let frames = try await render(try await server.url("/master.m3u8"), startPlayTime: 10, syncDecode: syncDecode)
        #expect(frames.error == nil)

        try #require(!frames.videoPresentations.isEmpty, "master resume produced no video frame")
        let firstVideoPresentation = try #require(frames.videoPresentations.first)
        let firstVideoRaw = try #require(frames.videoRawTimes.first)
        #expect(firstVideoPresentation >= 11.5)
        #expect(firstVideoPresentation < 11.8)
        #expect(firstVideoRaw >= 23)
        #expect(firstVideoRaw < 23.5)
        #expect(frames.videoPresentations.allSatisfy { $0 < 15.6 })
        #expect(frames.videoPresentations == frames.videoPresentations.sorted())

        try #require(!frames.audioPresentations.isEmpty, "master resume produced no audio frame")
        let firstAudioPresentation = try #require(frames.audioPresentations.first)
        let firstAudioRaw = try #require(frames.audioRawTimes.first)
        #expect(firstAudioPresentation >= 11.5)
        #expect(firstAudioPresentation < 11.6)
        #expect(firstAudioRaw >= 23)
        #expect(frames.audioPresentations.allSatisfy { $0 < 15.6 })
        #expect(frames.audioPresentations == frames.audioPresentations.sorted())
    }
}
