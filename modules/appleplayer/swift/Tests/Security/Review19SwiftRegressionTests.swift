// Codex Review #19 (5 P2 + 1 P3) — red->green regression tests.
//
// 1. Reentrant `shutdown()`/`prepareToPlay()` must reserve their place at call
//    time, so a worker command submitted afterwards wins regardless of when
//    the deferred main-actor application drains.
// 2. Seeking, early resume and looping must preserve the known playlist origin
//    and `#EXT-X-DISCONTINUITY` schedule, so a forward jump in a later segment
//    stays anchored at its playlist position.
// 3. Master-playlist schedule discovery must use the media playlist FFmpeg
//    actually opens: after redirects, when the first variant becomes
//    unavailable, and when the master came from custom AVIO.
// 4. Open EVENT/live playlists keep the discontinuities already known in the
//    snapshot instead of discarding playlists without `#EXT-X-ENDLIST`.
// 5. The optional schedule refetch has a bounded wall-clock budget, so a
//    trickling response cannot hold playback startup open.
// 6. A short forward jump across a tagged boundary is anchored by the tag,
//    not only by the packet-gap heuristic.
import AVFoundation
import Network
import Testing
@testable import KSPlayer

private func review19Fixture(_ name: String) -> URL {
    URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
}

/// `eventually` with a configurable deadline for tests whose red failure is a
/// missing state change instead of a slow one.
@MainActor
private func review19Eventually(_ description: String, timeout: Duration = .seconds(6),
                                until matches: () throws -> Bool) async throws {
    let deadline = ContinuousClock.now + timeout
    while try !matches() {
        try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
        try await Task.sleep(for: .milliseconds(10))
    }
}

// MARK: - Finding 1: reentrant shutdown/prepare ordering

/// A worker submission the callback waits for: the semaphore proves the
/// submission returned before the callback resumes.
private final class Review19WorkerSubmitter: @unchecked Sendable {
    private let engine: any MediaPlayerProtocol
    private let workerURL: URL?
    private let options: KSOptions?

    init(engine: any MediaPlayerProtocol, workerURL: URL? = nil, options: KSOptions? = nil) {
        self.engine = engine
        self.workerURL = workerURL
        self.options = options
    }

    func submitReplaceAndPrepare() {
        let submitted = DispatchSemaphore(value: 0)
        let engine = engine
        let url = workerURL!
        let options = options!
        Thread.detachNewThread {
            engine.replace(url: url, options: options)
            engine.prepareToPlay()
            submitted.signal()
        }
        _ = submitted.wait(timeout: .now() + 5)
    }

    func submitShutdown() {
        let submitted = DispatchSemaphore(value: 0)
        let engine = engine
        Thread.detachNewThread {
            engine.shutdown()
            submitted.signal()
        }
        _ = submitted.wait(timeout: .now() + 5)
    }
}

@MainActor
@Suite(.mediaFixture)
struct Review19ReentrantSourceCommandOrderTests {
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

    /// While the 8 s replace reports `.stopped`, the callback calls
    /// `shutdown()` and then waits for a worker to submit the 6 s replacement
    /// plus its prepare. The newer worker source must win; the older reentrant
    /// shutdown must not cancel it.
    @Test(arguments: EngineKind.allCases)
    func reentrantShutdownCannotCancelANewerWorkerReplacement(_ kind: EngineKind) async throws {
        let options = makeOptions()
        let engine = makeEngine(kind, url: review19Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        let replacement = review19Fixture("long-gop-video-only.mp4")
        let delegate = Review19ShutdownThenWorkerPrepareDelegate(
            engine: engine, workerURL: replacement, options: options
        )
        engine.delegate = delegate

        engine.replace(url: review19Fixture("long-gop-av.mp4"), options: options)
        try await review19Eventually("newest worker replacement prepared") {
            engine.isReadyToPlay && abs(engine.duration - 6) < 0.25
        }
        #expect(delegate.reentered)
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 6) < 0.25)

        // The superseded shutdown and any stale prepare must not drain later.
        try await Task.sleep(for: .milliseconds(300))
        #expect(engine.isReadyToPlay)
        #expect(abs(engine.duration - 6) < 0.25)
    }

    /// While the 8 s replace reports `.stopped`, the callback calls
    /// `prepareToPlay()` and then waits for a worker to submit `shutdown()`.
    /// The newer shutdown wins: the outer asset must not reopen or become
    /// ready.
    @Test(arguments: EngineKind.allCases)
    func reentrantPrepareCannotReviveANewerWorkerShutdown(_ kind: EngineKind) async throws {
        let options = makeOptions()
        let engine = makeEngine(kind, url: review19Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }
        let delegate = Review19PrepareThenWorkerShutdownDelegate(engine: engine)
        engine.delegate = delegate

        engine.replace(url: review19Fixture("long-gop-av.mp4"), options: options)
        try await review19Eventually("reentrant prepare observed", timeout: .seconds(3)) {
            delegate.reentered
        }
        // Give both the outer replacement and the worker shutdown time to
        // settle on main.
        try await Task.sleep(for: .milliseconds(900))
        #expect(engine.playbackState == .stopped)
        #expect(!engine.isReadyToPlay)

        // Nothing may reopen the outer 8 s asset after the shutdown.
        try await Task.sleep(for: .milliseconds(500))
        #expect(engine.playbackState == .stopped)
        #expect(!engine.isReadyToPlay)
        #expect(engine.duration < 7.5)
    }
}

/// On the outer replacement's `.stopped`, calls `shutdown()` and waits for a
/// worker to submit `replace(6 s)` followed by `prepareToPlay()`.
@MainActor
private final class Review19ShutdownThenWorkerPrepareDelegate: MediaPlayerDelegate {
    private let worker: Review19WorkerSubmitter
    private(set) var reentered = false

    init(engine: any MediaPlayerProtocol, workerURL: URL, options: KSOptions) {
        worker = Review19WorkerSubmitter(engine: engine, workerURL: workerURL, options: options)
    }

    func readyToPlay(player _: some MediaPlayerProtocol) {}

    func changeLoadState(player: some MediaPlayerProtocol) {
        guard !reentered, player.playbackState == .stopped else { return }
        reentered = true
        player.shutdown()
        worker.submitReplaceAndPrepare()
    }

    func changeBuffering(player _: some MediaPlayerProtocol, progress _: Int) {}
    func playBack(player _: some MediaPlayerProtocol, loopCount _: Int) {}
    func finish(player _: some MediaPlayerProtocol, error _: Error?) {}
}

/// On the outer replacement's `.stopped`, calls `prepareToPlay()` and waits for
/// a worker to submit `shutdown()`.
@MainActor
private final class Review19PrepareThenWorkerShutdownDelegate: MediaPlayerDelegate {
    private let worker: Review19WorkerSubmitter
    private(set) var reentered = false

    init(engine: any MediaPlayerProtocol) {
        worker = Review19WorkerSubmitter(engine: engine)
    }

    func readyToPlay(player _: some MediaPlayerProtocol) {}

    func changeLoadState(player: some MediaPlayerProtocol) {
        guard !reentered, player.playbackState == .stopped else { return }
        reentered = true
        player.prepareToPlay()
        worker.submitShutdown()
    }

    func changeBuffering(player _: some MediaPlayerProtocol, progress _: Int) {}
    func playBack(player _: some MediaPlayerProtocol, loopCount _: Int) {}
    func finish(player _: some MediaPlayerProtocol, error _: Error?) {}
}

// MARK: - Loopback HTTP fixture

private final class Review19HTTPFixture {
    struct Response {
        var status = 200
        var type = "text/plain"
        var body = Data()
        var headers = [String: String]()
        /// When set, the body is sent one byte at a time at this rate.
        var trickleBytesPerSecond: Double?
    }

    private let queue = DispatchQueue(label: "Review19HTTPFixture")
    private let listener: NWListener
    private let lock = NSLock()
    private var requestCounts = [String: Int]()
    private let respond: (String, Int) -> Response

    init(respond: @escaping (String, Int) -> Response) throws {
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

    private func nextRequestIndex(_ target: String) -> Int {
        lock.withLock {
            let index = (requestCounts[target] ?? 0) + 1
            requestCounts[target] = index
            return index
        }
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
            let target = String(startLine[1])
            let response = self.respond(target, self.nextRequestIndex(target))
            var head = "HTTP/1.1 \(response.status) Fixture\r\nContent-Type: \(response.type)\r\nContent-Length: \(response.body.count)\r\nConnection: close\r\n"
            for (name, value) in response.headers {
                head += "\(name): \(value)\r\n"
            }
            head += "\r\n"
            let body = startLine[0] == "HEAD" ? Data() : response.body
            if let rate = response.trickleBytesPerSecond {
                self.sendTrickled(connection, head: Data(head.utf8), body: body, rate: rate)
            } else {
                connection.send(content: Data(head.utf8) + body, completion: .contentProcessed { _ in connection.cancel() })
            }
        }
    }

    private func sendTrickled(_ connection: NWConnection, head: Data, body: Data, rate: Double) {
        connection.send(content: head, completion: .contentProcessed { [weak self] error in
            guard let self, error == nil else { connection.cancel(); return }
            self.sendTrickledByte(connection, body: body, index: 0, rate: rate)
        })
    }

    private func sendTrickledByte(_ connection: NWConnection, body: Data, index: Int, rate: Double) {
        guard index < body.count else { connection.cancel(); return }
        let byte = body.subdata(in: index ..< index + 1)
        let delay = 1.0 / max(rate, 0.01)
        queue.asyncAfter(deadline: .now() + delay) { [weak self] in
            guard let self else { connection.cancel(); return }
            connection.send(content: byte, completion: .contentProcessed { error in
                if error != nil {
                    connection.cancel()
                } else {
                    self.sendTrickledByte(connection, body: body, index: index + 1, rate: rate)
                }
            })
        }
    }
}

// MARK: - HLS fixtures and probes

private final class Review19BufferOptions: KSOptions {
    override func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive _: Bool) -> UInt8 { 128 }
    override func audioFrameMaxCount(fps _: Float, channelCount _: Int) -> UInt8 { 128 }
}

private final class Review19SourceProbe: MEPlayerDelegate {
    private let lock = NSLock()
    private var opened = false
    private var finished = false
    private var failure: NSError?

    var isOpen: Bool { lock.withLock { opened } }
    var isFinished: Bool { lock.withLock { finished } }
    var error: NSError? { lock.withLock { failure } }

    func sourceDidOpened(_: MEPlayerItem) { lock.withLock { opened = true } }
    func sourceDidFinished(_: MEPlayerItem) { lock.withLock { finished = true } }
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { lock.withLock { failure = error } }
    func sourceDidChange(_: MEPlayerItem, loadingState _: LoadingState) {}
    func sourceDidChange(oldBitRate _: Int64, newBitrate _: Int64) {}
}

private struct Review19Frame {
    let raw: TimeInterval
    let presented: TimeInterval
}

private struct Review19Frames {
    var video = [Review19Frame]()
    var audio = [Review19Frame]()
}

private func review19Drain(_ item: MEPlayerItem, into frames: inout Review19Frames) {
    while let frame = item.getVideoOutputRender(force: true) {
        frames.video.append(Review19Frame(raw: frame.seconds,
                                          presented: frame.presentationTime.seconds))
    }
    while let frame = item.getAudioOutputRender() {
        frames.audio.append(Review19Frame(raw: frame.seconds,
                                          presented: frame.presentationTime.seconds))
    }
}

private func review19MediaPlaylist(secondSegment: String,
                                   playlistType: String? = nil,
                                   mediaSequence: Int? = nil,
                                   discontinuitySequence: Int? = nil,
                                   endList: Bool = true) -> String {
    var lines = "#EXTM3U\n#EXT-X-TARGETDURATION:7\n"
    if let playlistType {
        lines += "#EXT-X-PLAYLIST-TYPE:\(playlistType)\n"
    }
    if let mediaSequence {
        lines += "#EXT-X-MEDIA-SEQUENCE:\(mediaSequence)\n"
    }
    if let discontinuitySequence {
        lines += "#EXT-X-DISCONTINUITY-SEQUENCE:\(discontinuitySequence)\n"
    }
    lines += "#EXTINF:7,\nfirst.ts\n#EXT-X-DISCONTINUITY\n#EXTINF:7,\n\(secondSegment)\n"
    if endList {
        lines += "#EXT-X-ENDLIST\n"
    }
    lines += "\n"
    return lines
}

private func review19MakeVODServer(secondSegment: String = "pts-forward-av-second.ts",
                                   playlistType: String? = nil,
                                   mediaSequence: Int? = nil,
                                   discontinuitySequence: Int? = nil,
                                   endList: Bool = true) throws -> Review19HTTPFixture {
    let first = try Data(contentsOf: review19Fixture("pts-reset-av-first.ts"))
    let second = try Data(contentsOf: review19Fixture(secondSegment))
    let playlist = review19MediaPlaylist(
        secondSegment: "second.ts",
        playlistType: playlistType,
        mediaSequence: mediaSequence,
        discontinuitySequence: discontinuitySequence,
        endList: endList
    )
    return try Review19HTTPFixture { target, _ in
        switch target {
        case "/vod.m3u8":
            return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(playlist.utf8))
        case "/first.ts": return .init(status: 200, type: "video/mp2t", body: first)
        case "/second.ts": return .init(status: 200, type: "video/mp2t", body: second)
        default: return .init(status: 404)
        }
    }
}

/// Asserts that the first frame after the forward jump is presented at its
/// playlist position (~8.5 s) rather than at its raw 20 s PTS.
private func review19ExpectAnchoredJump(_ frames: Review19Frames,
                                        rawThreshold: TimeInterval = 19.9,
                                        lower: TimeInterval = 8.3,
                                        upper: TimeInterval = 9.0) {
    let video = frames.video.first { $0.raw >= rawThreshold }
    let videoDiagnostics = "video frames: \(frames.video.count), max raw \(frames.video.map(\.raw).max() ?? -1)"
    #expect(video != nil, "fixture produced no post-jump video frame (\(videoDiagnostics))")
    if let video {
        #expect(video.presented >= lower && video.presented < upper,
                "post-jump video presented at \(video.presented), expected ~8.5")
    }
    let audio = frames.audio.first { $0.raw >= rawThreshold }
    #expect(audio != nil, "fixture produced no post-jump audio frame")
    if let audio {
        #expect(audio.presented >= lower && audio.presented < upper,
                "post-jump audio presented at \(audio.presented), expected ~8.5")
    }
    #expect(frames.video.allSatisfy { $0.presented < 16 },
            "an unanchored frame leaked past the presentation timeline")
}

@MainActor
private func review19Render(_ url: URL, startPlayTime: TimeInterval = 0,
                            syncDecode: Bool, isLoop: Bool = false) async throws -> Review19Frames {
    let options = Review19BufferOptions()
    options.hardwareDecode = false
    options.syncDecodeVideo = syncDecode
    options.syncDecodeAudio = syncDecode
    options.startPlayTime = startPlayTime
    options.isLoopPlay = isLoop
    let item = MEPlayerItem(url: url, options: options)
    let probe = Review19SourceProbe()
    item.delegate = probe
    defer { item.shutdown() }
    item.prepareToPlay()

    var frames = Review19Frames()
    if isLoop {
        // Drain through two cycles: the second post-jump cluster is produced
        // after the loop wraps back to the playlist start.
        try await review19Eventually("two looped HLS cycles", timeout: .seconds(20)) {
            review19Drain(item, into: &frames)
            return review19SecondCyclePostJumpFrame(frames.video) != nil
        }
    } else {
        try await review19Eventually("HLS playback drains", timeout: .seconds(20)) {
            review19Drain(item, into: &frames)
            return probe.isFinished || probe.error != nil
        }
    }
    #expect(probe.error == nil, "playback failed: \(String(describing: probe.error))")
    return frames
}

/// Finds the first post-jump frame of the second loop cycle: the loop wrap is
/// the first large backwards step in the presentation timeline.
private func review19SecondCyclePostJumpFrame(_ frames: [Review19Frame]) -> Review19Frame? {
    guard frames.count > 1 else { return nil }
    var wrapped = false
    for index in frames.indices.dropFirst() {
        if frames[index].presented < frames[index - 1].presented - 1 {
            wrapped = true
        }
        if wrapped, frames[index].raw >= 19.9 {
            return frames[index]
        }
    }
    return nil
}

// MARK: - Finding 2: seeking, early resume and looping keep the anchor

@MainActor
@Suite(.mediaFixture)
struct Review19HLSSeekAndResumeAnchoringTests {
    /// A seek to 1 s after open restarts the demuxer in the first segment; the
    /// later forward jump must still anchor at its playlist position.
    @Test(arguments: [false, true])
    func seekAfterOpenKeepsTheDiscontinuityAnchor(syncDecode: Bool) async throws {
        let server = try review19MakeVODServer()
        defer { server.stop() }

        let options = Review19BufferOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecode
        options.syncDecodeAudio = syncDecode
        let item = MEPlayerItem(url: try await server.url("/vod.m3u8"), options: options)
        let probe = Review19SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()

        var frames = Review19Frames()
        try await review19Eventually("opening frames before the seek") {
            review19Drain(item, into: &frames)
            return frames.video.count >= 2
        }
        var sought: Bool?
        item.seek(time: 1.0) { sought = $0 }
        try await review19Eventually("seek completion") {
            review19Drain(item, into: &frames)
            return sought != nil
        }
        #expect(sought == true)
        try await review19Eventually("playback after the seek drains", timeout: .seconds(20)) {
            review19Drain(item, into: &frames)
            return probe.isFinished || probe.error != nil
        }
        #expect(probe.error == nil)
        review19ExpectAnchoredJump(frames)
    }

    /// `startPlayTime = 4.5` resumes inside the first segment before any
    /// packet was read. The first packet after that seek is not the playlist
    /// origin, so the timeline must fall back to the known container origin.
    @Test(arguments: [false, true])
    func earlyResumeKeepsThePlaylistOrigin(syncDecode: Bool) async throws {
        let server = try review19MakeVODServer()
        defer { server.stop() }
        let frames = try await review19Render(try await server.url("/vod.m3u8"),
                                              startPlayTime: 4.5, syncDecode: syncDecode)
        review19ExpectAnchoredJump(frames)
    }

    /// Looping rewinds to the playlist start, then crosses the tagged
    /// boundary again; the second cycle's jump must stay anchored.
    @Test(arguments: [false, true])
    func loopingKeepsTheDiscontinuityAnchor(syncDecode: Bool) async throws {
        let server = try review19MakeVODServer()
        defer { server.stop() }
        let frames = try await review19Render(try await server.url("/vod.m3u8"),
                                              syncDecode: syncDecode, isLoop: true)
        let frame = try #require(review19SecondCyclePostJumpFrame(frames.video),
                                 "the second loop cycle produced no post-jump video frame")
        #expect(frame.presented >= 8.3 && frame.presented < 9.0,
                "second-cycle video jump presented at \(frame.presented), expected ~8.5")

        let audioCandidates = frames.audio.filter { $0.raw >= 19.9 }
        #expect(audioCandidates.count >= 2, "the second loop cycle produced no post-jump audio frame")
        if audioCandidates.count >= 2 {
            let audio = audioCandidates[1]
            #expect(audio.presented >= 8.3 && audio.presented < 9.0,
                    "second-cycle audio jump presented at \(audio.presented), expected ~8.5")
        }
    }
}

// MARK: - Finding 3: master playlist discovery follows the played rendition

private final class Review19DataInput: AbstractAVIOContext {
    private let data: Data
    private let lock = NSLock()
    private var position = 0
    private var readCount = 0

    var reads: Int { lock.withLock { readCount } }

    init(_ text: String) {
        data = Data(text.utf8)
        super.init(bufferSize: 4096)
    }

    override func read(buffer: UnsafePointer<UInt8>?, size: Int32) -> Int32 {
        lock.withLock {
            guard let buffer, position < data.count else { return AVError.eof.code }
            let count = min(Int(size), data.count - position)
            data.copyBytes(to: UnsafeMutablePointer(mutating: buffer), from: position ..< position + count)
            position += count
            readCount += 1
            return Int32(count)
        }
    }

    override func seek(offset: Int64, whence: Int32) -> Int64 {
        lock.withLock {
            let target: Int64
            switch whence {
            case SEEK_SET: target = offset
            case SEEK_CUR: target = Int64(position) + offset
            case SEEK_END: target = Int64(data.count) + offset
            default: return -1
            }
            guard target >= 0, target <= data.count else { return -1 }
            position = Int(target)
            return target
        }
    }

    override func fileSize() -> Int64 { Int64(data.count) }
}

private final class Review19CustomMasterOptions: KSOptions {
    private let manifest: String
    private(set) var input: Review19DataInput?

    init(manifest: String) {
        self.manifest = manifest
        super.init()
    }

    override func process(url _: URL) -> AbstractAVIOContext? {
        let input = Review19DataInput(manifest)
        self.input = input
        return input
    }
}

@MainActor
@Suite(.mediaFixture)
struct Review19HLSMasterPlaylistDiscoveryTests {
    /// (a) The master is reached through a redirect and its variant URI is
    /// relative to the redirected location.
    @Test(arguments: [false, true])
    func redirectedMasterResolvesVariantsAgainstTheFinalURL(syncDecode: Bool) async throws {
        let first = try Data(contentsOf: review19Fixture("pts-reset-av-first.ts"))
        let second = try Data(contentsOf: review19Fixture("pts-forward-av-second.ts"))
        let media = review19MediaPlaylist(secondSegment: "second.ts")
        let master = """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=1280000,CODECS="avc1.64001e,mp4a.40.2"
        vod.m3u8?revision=1

        """
        let server = try Review19HTTPFixture { target, _ in
            switch target {
            case "/redirect.m3u8":
                return .init(status: 302, headers: ["Location": "/nested/master.m3u8"])
            case "/nested/master.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(master.utf8))
            case "/nested/vod.m3u8?revision=1":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(media.utf8))
            case "/nested/first.ts": return .init(status: 200, type: "video/mp2t", body: first)
            case "/nested/second.ts": return .init(status: 200, type: "video/mp2t", body: second)
            default: return .init(status: 404)
            }
        }
        defer { server.stop() }

        let frames = try await review19Render(try await server.url("/redirect.m3u8"), syncDecode: syncDecode)
        review19ExpectAnchoredJump(frames)
    }

    /// (b) The first variant answers 410 on its second request; the schedule
    /// must be discovered from the rendition FFmpeg actually plays.
    @Test(arguments: [false, true])
    func unavailableFirstVariantFallsBackToThePlayedRendition(syncDecode: Bool) async throws {
        let first = try Data(contentsOf: review19Fixture("pts-reset-av-first.ts"))
        let second = try Data(contentsOf: review19Fixture("pts-forward-av-second.ts"))
        let media = review19MediaPlaylist(secondSegment: "second.ts")
        let master = """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=500000,CODECS="avc1.64001e,mp4a.40.2"
        v1.m3u8
        #EXT-X-STREAM-INF:BANDWIDTH=1280000,CODECS="avc1.64001e,mp4a.40.2"
        v2.m3u8

        """
        let server = try Review19HTTPFixture { target, index in
            switch target {
            case "/master.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(master.utf8))
            case "/v1.m3u8":
                return index == 1
                    ? .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(media.utf8))
                    : .init(status: 410)
            case "/v2.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(media.utf8))
            case "/first.ts": return .init(status: 200, type: "video/mp2t", body: first)
            case "/second.ts": return .init(status: 200, type: "video/mp2t", body: second)
            default: return .init(status: 404)
            }
        }
        defer { server.stop() }

        let frames = try await review19Render(try await server.url("/master.m3u8"), syncDecode: syncDecode)
        review19ExpectAnchoredJump(frames)
    }

    /// (c) The master arrives through custom AVIO while the variants are
    /// ordinary HTTP renditions.
    @Test(arguments: [false, true])
    func customIOMasterFetchesTheHTTPRenditionSchedule(syncDecode: Bool) async throws {
        let server = try review19MakeVODServer()
        defer { server.stop() }

        let mediaURL = try await server.url("/vod.m3u8")
        let master = """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=1280000,CODECS="avc1.64001e,mp4a.40.2"
        \(mediaURL.absoluteString)

        """
        let options = Review19CustomMasterOptions(manifest: master)
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecode
        options.syncDecodeAudio = syncDecode
        // A custom transport normally fronts a remote URL: its protocol
        // whitelist admits the HTTP renditions the master references.
        let masterURL = try #require(URL(string: "https://review19.invalid/custom-master.m3u8"))
        let item = MEPlayerItem(url: masterURL, options: options)
        let probe = Review19SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()

        var frames = Review19Frames()
        try await review19Eventually("custom master playback drains", timeout: .seconds(20)) {
            review19Drain(item, into: &frames)
            return probe.isFinished || probe.error != nil
        }
        #expect(probe.error == nil,
                "custom master playback failed: \(String(describing: probe.error)); custom reads: \(String(describing: options.input?.reads))")
        review19ExpectAnchoredJump(frames)
    }
}

// MARK: - Finding 4: open EVENT/live playlists keep their discontinuities

@MainActor
@Suite(.mediaFixture)
struct Review19HLSOpenPlaylistScheduleTests {
    enum OpenPlaylistKind: String, CaseIterable, Sendable {
        case event
        case live
    }

    @Test(arguments: OpenPlaylistKind.allCases, [false, true])
    func openPlaylistKeepsKnownDiscontinuities(_ kind: OpenPlaylistKind, syncDecode: Bool) async throws {
        // The EVENT snapshot has no `#EXT-X-ENDLIST`, and the live snapshot
        // also starts at a non-zero media/discontinuity sequence.
        let server: Review19HTTPFixture
        switch kind {
        case .event:
            server = try review19MakeVODServer(playlistType: "EVENT", endList: false)
        case .live:
            server = try review19MakeVODServer(mediaSequence: 5, discontinuitySequence: 3, endList: false)
        }
        defer { server.stop() }

        let options = Review19BufferOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecode
        options.syncDecodeAudio = syncDecode
        let item = MEPlayerItem(url: try await server.url("/vod.m3u8"), options: options)
        let probe = Review19SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()

        var frames = Review19Frames()
        // Open EVENT/live playlists have no final EOF; stop at the jump.
        try await review19Eventually("open playlist reaches the tagged boundary", timeout: .seconds(20)) {
            review19Drain(item, into: &frames)
            return frames.video.contains { $0.raw >= 19.9 } || probe.error != nil
        }
        #expect(probe.error == nil)
        review19ExpectAnchoredJump(frames)
    }
}

// MARK: - Finding 5: bounded optional refetch

@MainActor
@Suite(.mediaFixture)
struct Review19HLSOptionalRefetchBudgetTests {
    /// The selected variant is served promptly on FFmpeg's first request; the
    /// schedule refetch trickles one byte per second. Startup must not wait
    /// for the trickle.
    @Test func tricklingScheduleRefetchDoesNotBlockStartup() async throws {
        let first = try Data(contentsOf: review19Fixture("pts-reset-av-first.ts"))
        let second = try Data(contentsOf: review19Fixture("pts-forward-av-second.ts"))
        let media = review19MediaPlaylist(secondSegment: "second.ts")
        let master = """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=1280000,CODECS="avc1.64001e,mp4a.40.2"
        vod.m3u8

        """
        let server = try Review19HTTPFixture { target, index in
            switch target {
            case "/master.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(master.utf8))
            case "/vod.m3u8":
                if index == 1 {
                    return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(media.utf8))
                }
                // The optional schedule refetch trickles.
                return .init(status: 200, type: "application/vnd.apple.mpegurl",
                             body: Data("#EXTM".utf8), trickleBytesPerSecond: 1)
            case "/first.ts": return .init(status: 200, type: "video/mp2t", body: first)
            case "/second.ts": return .init(status: 200, type: "video/mp2t", body: second)
            default: return .init(status: 404)
            }
        }
        defer { server.stop() }

        let options = Review19BufferOptions()
        options.hardwareDecode = false
        let item = MEPlayerItem(url: try await server.url("/master.m3u8"), options: options)
        let probe = Review19SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        let started = ContinuousClock.now
        item.prepareToPlay()
        try await review19Eventually("item opens despite the trickling refetch", timeout: .seconds(4.5)) {
            probe.isOpen
        }
        let elapsed = ContinuousClock.now - started
        #expect(elapsed < .seconds(4),
                "startup was held open by the optional refetch for \(elapsed)")
        #expect(probe.error == nil)
        // Playback still produces frames from the promptly served rendition.
        var frames = Review19Frames()
        try await review19Eventually("frames after the aborted refetch", timeout: .seconds(10)) {
            review19Drain(item, into: &frames)
            return !frames.video.isEmpty
        }
    }
}

// MARK: - Finding 6: short forward jump across a tagged boundary

@MainActor
@Suite(.mediaFixture)
struct Review19HLSShortForwardJumpTests {
    /// The second segment is remuxed with `-output_ts_offset 7.8`: its first
    /// video frame is at raw PTS 9.264. The jump is shorter than the 1 s
    /// packet-gap heuristic, so only the tagged boundary can anchor it.
    @Test(arguments: [false, true])
    func shortForwardJumpAnchorsAtTheTaggedBoundary(syncDecode: Bool) async throws {
        let server = try review19MakeVODServer(secondSegment: "pts-short-jump-av-second.ts")
        defer { server.stop() }

        let frames = try await review19Render(try await server.url("/vod.m3u8"), syncDecode: syncDecode)
        // The video's first segment starts at raw PTS 1.4 (B-frames); its
        // playlist position crosses 7 s at ~8.4.
        let video = try #require(frames.video.first { $0.raw >= 9.2 },
                                 "fixture produced no short-jump video frame")
        #expect(video.presented >= 8.3 && video.presented < 9.0,
                "short forward jump presented at \(video.presented), expected ~8.6")
        let audio = try #require(frames.audio.first { $0.raw >= 9.1 },
                                 "fixture produced no short-jump audio frame")
        #expect(audio.presented >= 8.3 && audio.presented < 9.0,
                "short forward audio jump presented at \(audio.presented), expected ~8.5")
        #expect(frames.video.allSatisfy { $0.presented < 16 })
        #expect(frames.audio.allSatisfy { $0.presented < 16 })
    }
}
