// Codex Review #20 (1 P1 + 5 P2) — red->green regression tests.
//
// 1. Manifest-derived `#EXT-X-MEDIA-SEQUENCE` / `#EXT-X-DISCONTINUITY-SEQUENCE`
//    values near `Int.max` must saturate instead of trapping.
// 2. A stale deferred `prepareToPlay()` must not clear a newer shutdown's stop
//    intent before its own reservation is rejected.
// 3. Master-playlist schedule discovery must follow the rendition FFmpeg
//    actually reads, not the first listed variant.
// 4. An uninterrupted EVENT/live reload that appends a tagged discontinuity
//    must refresh the schedule before mapping the new segment.
// 5. Boundary positions are relative to `select_cur_seq_no`'s start segment,
//    and a positive `live_start_index` selects that zero-based segment.
// 6. A short forward jump must put audio and video on the same boundary even
//    when one stream crosses it first.
import AVFoundation
import Foundation
import Network
import Testing
@testable import KSPlayer

private func review20Fixture(_ name: String) -> URL {
    URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
}

@MainActor
private func review20Eventually(_ description: String, timeout: Duration = .seconds(6),
                                until matches: () throws -> Bool) async throws {
    let deadline = ContinuousClock.now + timeout
    while try !matches() {
        try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
        try await Task.sleep(for: .milliseconds(10))
    }
}

// MARK: - Findings 1, 5 and 6: schedule arithmetic (unit)

struct Review20HLSScheduleArithmeticTests {
    /// The P1: a manifest sequence at `Int.max` used to trap on `+ index`.
    @Test func manifestSequencesAtIntMaxSaturateInsteadOfTrapping() throws {
        let manifest = """
        #EXTM3U
        #EXT-X-TARGETDURATION:7
        #EXT-X-MEDIA-SEQUENCE:\(Int.max)
        #EXT-X-DISCONTINUITY-SEQUENCE:\(Int.max)
        #EXTINF:7,
        first.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7,
        second.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7,
        third.ts
        """
        let schedule = try #require(parseHLSMediaPlaylist(manifest))
        #expect(schedule.segments.count == 3)
        #expect(schedule.segments.allSatisfy { $0.mediaSequence == Int.max })
        #expect(schedule.boundaries.count == 2)
        #expect(schedule.boundaries.allSatisfy { $0.discontinuitySequence == Int.max })
        #expect(schedule.boundaries.allSatisfy { $0.mediaSequence == Int.max })
    }

    @Test func outOfRangeManifestSequenceFallsBackToTheDefault() throws {
        let manifest = """
        #EXTM3U
        #EXT-X-MEDIA-SEQUENCE:9223372036854775808
        #EXT-X-DISCONTINUITY-SEQUENCE:-9223372036854775809
        #EXTINF:7,
        first.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7,
        second.ts
        """
        let schedule = try #require(parseHLSMediaPlaylist(manifest))
        #expect(schedule.segments[0].mediaSequence == 0)
        #expect(schedule.segments[1].mediaSequence == 1)
        #expect(schedule.boundaries[0].discontinuitySequence == 0)
    }

    /// FFmpeg 6.1 `select_cur_seq_no`: negative counts from the end (clamped
    /// at 0), a non-negative value is a zero-based index clamped to the last
    /// segment. The old code used `max(count + index, 0)` for both, so
    /// `live_start_index = 1` picked the last segment.
    @Test func startPositionMatchesSelectCurSeqNo() {
        let schedule = HLSPlaylistSchedule(
            segments: (0 ..< 5).map {
                HLSPlaylistSchedule.Segment(mediaSequence: $0, start: Double($0) * 7, duration: 7)
            },
            boundaries: [],
            isComplete: false
        )
        #expect(schedule.startPosition(liveStartIndex: -3) == 14)
        #expect(schedule.startPosition(liveStartIndex: -1) == 28)
        #expect(schedule.startPosition(liveStartIndex: 0) == 0)
        #expect(schedule.startPosition(liveStartIndex: 1) == 7)
        #expect(schedule.startPosition(liveStartIndex: 4) == 28)
        #expect(schedule.startPosition(liveStartIndex: 99) == 28)
        #expect(schedule.startPosition(liveStartIndex: Int.max) == 28)
        #expect(schedule.startPosition(liveStartIndex: Int.min) == 0)

        let complete = HLSPlaylistSchedule(segments: schedule.segments, boundaries: [],
                                           isComplete: true)
        #expect(complete.startPosition(liveStartIndex: 1) == 0)
    }

    /// The tag before segment 4 of a four-segment window is 14 s after a
    /// default (-3) live start at segment 2, not 21 s.
    @Test func discontinuityPositionsAreRelativeToTheLiveStartSegment() {
        let schedule = HLSPlaylistSchedule(
            segments: (0 ..< 4).map {
                HLSPlaylistSchedule.Segment(mediaSequence: $0, start: Double($0) * 7, duration: 7)
            },
            boundaries: [
                HLSPlaylistSchedule.Boundary(mediaSequence: 3, discontinuitySequence: 0, position: 21),
            ],
            isComplete: false
        )
        let start = schedule.startPosition(liveStartIndex: -3)
        #expect(start == 7)
        #expect(schedule.discontinuityPositions(relativeTo: start) == [14])
        #expect(schedule.discontinuityPositions(relativeTo: 0) == [21])
        // A boundary exactly at the playback start begins that epoch.
        let atStart = HLSPlaylistSchedule(
            segments: schedule.segments,
            boundaries: [.init(mediaSequence: 2, discontinuitySequence: 0, position: 14)],
            isComplete: false
        )
        #expect(atStart.discontinuityPositions(relativeTo: 14).isEmpty)
    }

    /// Both tracks stream a short jump (0.8 s) across the tagged boundary;
    /// the second stream must apply the exact transition the first one
    /// anchored instead of falling back to its old timeline.
    @Test func shortForwardJumpKeepsAudioAndVideoOnTheSameBoundary() {
        var timeline = HLSPresentationTimeline(discontinuities: [CMTime(seconds: 7)])
        _ = timeline.apply(dts: CMTime(seconds: 1.4), duration: CMTime(seconds: 0.04),
                           pts: CMTime(seconds: 1.4), stream: 0)
        _ = timeline.apply(dts: CMTime(seconds: 1.4), duration: CMTime(seconds: 0.02),
                           pts: CMTime(seconds: 1.4), stream: 1)
        // Last packets of the first segment, just before the tag.
        _ = timeline.apply(dts: CMTime(seconds: 8.3), duration: CMTime(seconds: 0.04),
                           pts: CMTime(seconds: 8.3), stream: 0)
        let audioNear = timeline.apply(dts: CMTime(seconds: 8.36), duration: CMTime(seconds: 0.02),
                                       pts: CMTime(seconds: 8.36), stream: 1)
        #expect(!audioNear.startsDiscontinuity)

        // First packets of the remuxed second segment: only 0.7 s after the
        // previous packet, so the packet-gap heuristic alone cannot see it.
        let videoJump = timeline.apply(dts: CMTime(seconds: 9.064), duration: CMTime(seconds: 0.04),
                                       pts: CMTime(seconds: 9.064), stream: 0)
        #expect(videoJump.startsDiscontinuity)
        let audioJump = timeline.apply(dts: CMTime(seconds: 9.104), duration: CMTime(seconds: 0.02),
                                       pts: CMTime(seconds: 9.104), stream: 1)
        #expect(audioJump.startsDiscontinuity,
                "audio's short jump was not recognised as the same tagged boundary")
        #expect(audioJump.offset == videoJump.offset,
                "audio took a different transition than video at the same boundary")
        #expect(abs(9.064 + videoJump.offset.seconds - 8.4) < 0.001)
        #expect(abs(9.104 + audioJump.offset.seconds - 8.44) < 0.001,
                "audio presented at \(9.104 + audioJump.offset.seconds) instead of the 8.4 boundary")

        // The next audio packet inside the new epoch stays on the transition.
        let audioNext = timeline.apply(dts: CMTime(seconds: 9.144), duration: CMTime(seconds: 0.02),
                                       pts: CMTime(seconds: 9.144), stream: 1)
        #expect(!audioNext.startsDiscontinuity)
        #expect(audioNext.offset == audioJump.offset)
    }

    /// A packet that merely lands on the tag's `#EXTINF` position with a
    /// normal inter-packet step is not a jump, even after a sibling stream
    /// anchored itself. Treating it as one drains the decoder mid-segment.
    @Test func normalStepNearTheTaggedBoundaryDoesNotStartAnEpoch() {
        var timeline = HLSPresentationTimeline(discontinuities: [CMTime(seconds: 7)])
        // Video anchors the short jump at the tag; audio is still streaming
        // the first segment and has not adopted the new offset yet.
        _ = timeline.apply(dts: CMTime(seconds: 1.4), duration: CMTime(seconds: 0.08),
                           pts: CMTime(seconds: 1.4), stream: 0)
        _ = timeline.apply(dts: CMTime(seconds: 1.4), duration: CMTime(seconds: 0.08),
                           pts: CMTime(seconds: 1.4), stream: 1)
        _ = timeline.apply(dts: CMTime(seconds: 8.24), duration: CMTime(seconds: 0.08),
                           pts: CMTime(seconds: 8.24), stream: 1)
        let videoJump = timeline.apply(dts: CMTime(seconds: 9.064), duration: CMTime(seconds: 0.08),
                                       pts: CMTime(seconds: 9.064), stream: 0)
        #expect(videoJump.startsDiscontinuity)

        _ = timeline.apply(dts: CMTime(seconds: 8.32), duration: CMTime(seconds: 0.08),
                           pts: CMTime(seconds: 8.32), stream: 1)
        // A normal inter-packet step that happens to cross the tag's EXTINF
        // position is not a jump: it must stay on the first segment's epoch.
        let nearTag = timeline.apply(dts: CMTime(seconds: 8.40), duration: CMTime(seconds: 0.08),
                                     pts: CMTime(seconds: 8.40), stream: 1)
        #expect(!nearTag.startsDiscontinuity,
                "a normal step across the tag's EXTINF position started a new epoch")
        #expect(nearTag.offset.seconds == 0)
    }

    /// Open-playlist refreshes only fire at the end of the known schedule or
    /// on a timestamp jump/reset, never for continuous packets.
    @Test func scheduleRefreshPredicateIgnoresContinuousPackets() {
        var timeline = HLSPresentationTimeline()
        _ = timeline.apply(dts: CMTime(seconds: 1.4), duration: CMTime(seconds: 0.04),
                           pts: CMTime(seconds: 1.4), stream: 0)
        #expect(!timeline.needsScheduleRefresh(dts: CMTime(seconds: 1.44), stream: 0, scheduleEnd: 7))
        #expect(timeline.needsScheduleRefresh(dts: CMTime(seconds: 8.4), stream: 0, scheduleEnd: 7))
        _ = timeline.apply(dts: CMTime(seconds: 8.4), duration: CMTime(seconds: 0.04),
                           pts: CMTime(seconds: 8.4), stream: 0)
        #expect(!timeline.needsScheduleRefresh(dts: CMTime(seconds: 8.44), stream: 0, scheduleEnd: 14))
        #expect(timeline.needsScheduleRefresh(dts: CMTime(seconds: 20), stream: 0, scheduleEnd: 14))
    }
}

// MARK: - Finding 2: a stale prepare cannot suppress a newer shutdown

/// A worker submission the delegate waits for, so the shutdown lands while the
/// replacement is still mutating.
private final class Review20WorkerSubmitter: @unchecked Sendable {
    private let engine: any MediaPlayerProtocol

    init(engine: any MediaPlayerProtocol) {
        self.engine = engine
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
private final class Review20PrepareThenWorkerShutdownDelegate: MediaPlayerDelegate {
    private let worker: Review20WorkerSubmitter
    private(set) var reentered = false

    init(engine: any MediaPlayerProtocol) {
        worker = Review20WorkerSubmitter(engine: engine)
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

@MainActor
@Suite(.mediaFixture)
struct Review20PrepareShutdownOrderingTests {
    /// The newer worker shutdown must apply: its `shutdownOnMainThread` clears
    /// `prepareTime`, while the superseded deferred prepare only marked the
    /// engine dirty. Before the fix the stale prepare cleared the stop intent
    /// and the shutdown no-oped, leaving the sentinel `prepareTime` in place.
    @Test func stalePrepareCannotCancelANewerWorkerShutdown() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.hardwareDecode = false
        let engine = KSMEPlayer(url: review20Fixture("silent.mp4"), options: options)
        defer { engine.shutdown() }

        let replacementOptions = KSOptions()
        replacementOptions.registerRemoteControll = false
        replacementOptions.hardwareDecode = false
        replacementOptions.prepareTime = 123

        let delegate = Review20PrepareThenWorkerShutdownDelegate(engine: engine)
        engine.delegate = delegate
        engine.replace(url: review20Fixture("long-gop-av.mp4"), options: replacementOptions)

        try await review20Eventually("reentrant prepare observed", timeout: .seconds(3)) {
            delegate.reentered
        }
        try await Task.sleep(for: .milliseconds(900))
        #expect(engine.playbackState == .stopped)
        #expect(replacementOptions.prepareTime == 0,
                "the stale prepare cleared the newer shutdown's stop intent")
        #expect(!engine.isReadyToPlay)
    }
}

// MARK: - Loopback HTTP fixture

private final class Review20HTTPFixture {
    struct Response {
        var status = 200
        var type = "text/plain"
        var body = Data()
        var headers = [String: String]()
    }

    private let queue = DispatchQueue(label: "Review20HTTPFixture")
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
        try await review20Eventually("loopback listener") { (listener.port?.rawValue ?? 0) > 0 }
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
            connection.send(content: Data(head.utf8) + body, completion: .contentProcessed { _ in connection.cancel() })
        }
    }
}

// MARK: - HLS probes

private class Review20BufferOptions: KSOptions {
    override func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive _: Bool) -> UInt8 { 128 }
    override func audioFrameMaxCount(fps _: Float, channelCount _: Int) -> UInt8 { 128 }
}

private final class Review20WantedSecondVariantOptions: Review20BufferOptions {
    override func wantedVideo(tracks: [MediaPlayerTrack]) -> Int? {
        tracks.count > 1 ? 1 : nil
    }

    override func wantedAudio(tracks: [MediaPlayerTrack]) -> Int? {
        tracks.count > 1 ? 1 : nil
    }
}

private final class Review20SourceProbe: MEPlayerDelegate {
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

private struct Review20Frame {
    let raw: TimeInterval
    let presented: TimeInterval
}

private struct Review20Frames {
    var video = [Review20Frame]()
    var audio = [Review20Frame]()
}

private func review20Drain(_ item: MEPlayerItem, into frames: inout Review20Frames) {
    while let frame = item.getVideoOutputRender(force: true) {
        frames.video.append(Review20Frame(raw: frame.seconds,
                                          presented: frame.presentationTime.seconds))
    }
    while let frame = item.getAudioOutputRender() {
        frames.audio.append(Review20Frame(raw: frame.seconds,
                                          presented: frame.presentationTime.seconds))
    }
}

private func review20MediaPlaylist(segments: [String],
                                   discontinuityBefore: Int? = nil,
                                   playlistType: String? = nil,
                                   endList: Bool = true) -> String {
    var lines = "#EXTM3U\n#EXT-X-TARGETDURATION:7\n"
    if let playlistType {
        lines += "#EXT-X-PLAYLIST-TYPE:\(playlistType)\n"
    }
    for (index, segment) in segments.enumerated() {
        if index == discontinuityBefore {
            lines += "#EXT-X-DISCONTINUITY\n"
        }
        lines += "#EXTINF:7,\n\(segment)\n"
    }
    if endList {
        lines += "#EXT-X-ENDLIST\n"
    }
    return lines
}

private func review20FirstSegment() throws -> Data {
    try Data(contentsOf: review20Fixture("pts-reset-av-first.ts"))
}

private func review20Segment(_ name: String) throws -> Data {
    try Data(contentsOf: review20Fixture(name))
}

@MainActor
private func review20Render(_ url: URL, options: KSOptions,
                            rawThreshold: TimeInterval = 19.9) async throws -> Review20Frames {
    let item = MEPlayerItem(url: url, options: options)
    let probe = Review20SourceProbe()
    item.delegate = probe
    defer { item.shutdown() }
    item.prepareToPlay()

    var frames = Review20Frames()
    try await review20Eventually("HLS playback reaches the post-jump segment", timeout: .seconds(20)) {
        review20Drain(item, into: &frames)
        return frames.video.contains { $0.raw >= rawThreshold } || probe.isFinished || probe.error != nil
    }
    #expect(probe.error == nil, "playback failed: \(String(describing: probe.error))")
    return frames
}

/// Asserts that the tagged forward jump presents at the expected boundary
/// position instead of its raw ~20 s timestamp.
private func review20ExpectPostJumpPresented(_ frames: Review20Frames,
                                             lower: TimeInterval,
                                             upper: TimeInterval) {
    let videoDiagnostics = "video frames: \(frames.video.count), max raw \(frames.video.map(\.raw).max() ?? -1)"
    let video = frames.video.first { $0.raw >= 19.9 }
    #expect(video != nil, "fixture produced no post-jump video frame (\(videoDiagnostics))")
    if let video {
        #expect(video.presented >= lower && video.presented <= upper,
                "post-jump video presented at \(video.presented), expected \(lower)...\(upper)")
    }
    let audio = frames.audio.first { $0.raw >= 19.9 }
    #expect(audio != nil, "fixture produced no post-jump audio frame")
    if let audio {
        #expect(audio.presented >= lower && audio.presented <= upper,
                "post-jump audio presented at \(audio.presented), expected \(lower)...\(upper)")
    }
}

private func review20EventOptions() -> Review20BufferOptions {
    let options = Review20BufferOptions()
    options.hardwareDecode = false
    options.syncDecodeVideo = true
    options.syncDecodeAudio = true
    return options
}

// MARK: - Finding 3: master discovery follows the played rendition

@MainActor
@Suite(.mediaFixture)
struct Review20HLSMasterRenditionTests {
    /// Variant 1 has no discontinuity; variant 2 (selected by `wantedVideo`)
    /// does. The schedule must come from variant 2, or the post-jump segment
    /// presents at its raw ~20 s timestamp.
    @Test func scheduleComesFromTheSelectedVariant() async throws {
        let first = try review20FirstSegment()
        let second = try review20Segment("pts-forward-av-second.ts")
        let withoutDiscontinuity = review20MediaPlaylist(segments: ["first.ts"])
        let withDiscontinuity = review20MediaPlaylist(segments: ["first.ts", "second.ts"],
                                                      discontinuityBefore: 1)
        let master = """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=500000,CODECS="avc1.64001e,mp4a.40.2"
        v1.m3u8
        #EXT-X-STREAM-INF:BANDWIDTH=1280000,CODECS="avc1.64001e,mp4a.40.2"
        v2.m3u8

        """
        let server = try Review20HTTPFixture { target, _ in
            switch target {
            case "/master.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(master.utf8))
            case "/v1.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(withoutDiscontinuity.utf8))
            case "/v2.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(withDiscontinuity.utf8))
            case "/first.ts": return .init(status: 200, type: "video/mp2t", body: first)
            case "/second.ts": return .init(status: 200, type: "video/mp2t", body: second)
            default: return .init(status: 404)
            }
        }
        defer { server.stop() }

        let options = Review20WantedSecondVariantOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = true
        options.syncDecodeAudio = true
        let frames = try await review20Render(try await server.url("/master.m3u8"), options: options)
        review20ExpectPostJumpPresented(frames, lower: 8.2, upper: 9.0)
    }
}

// MARK: - Finding 4: uninterrupted EVENT playback picks up appended tags

@MainActor
@Suite(.mediaFixture)
struct Review20HLSOpenPlaylistRefreshTests {
    /// The first reload appends a tagged discontinuity forward jump while
    /// playback runs uninterrupted. Without a schedule refresh the new
    /// segment keeps its raw ~20 s timestamps.
    @Test func appendedDiscontinuityRefreshesTheOpenSchedule() async throws {
        let first = try review20FirstSegment()
        let second = try review20Segment("pts-forward-av-second.ts")
        let initial = review20MediaPlaylist(segments: ["first.ts"], playlistType: "EVENT", endList: false)
        let appended = review20MediaPlaylist(segments: ["first.ts", "second.ts"],
                                             discontinuityBefore: 1, playlistType: "EVENT", endList: false)
        // The appended version only becomes visible once playback has begun
        // reading the first segment, so neither FFmpeg's header parse nor the
        // open-time schedule snapshot can already know the discontinuity.
        let servedFirstSegment = NSLock()
        var firstSegmentServed = false
        let server = try Review20HTTPFixture { target, _ in
            switch target {
            case "/event.m3u8":
                let served = servedFirstSegment.withLock { firstSegmentServed }
                let manifest = served ? appended : initial
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(manifest.utf8))
            case "/first.ts":
                servedFirstSegment.withLock { firstSegmentServed = true }
                return .init(status: 200, type: "video/mp2t", body: first)
            case "/second.ts": return .init(status: 200, type: "video/mp2t", body: second)
            default: return .init(status: 404)
            }
        }
        defer { server.stop() }

        let frames = try await review20Render(try await server.url("/event.m3u8"),
                                              options: review20EventOptions())
        review20ExpectPostJumpPresented(frames, lower: 8.2, upper: 9.0)
    }
}

// MARK: - Finding 5: live-start boundary positions

@MainActor
@Suite(.mediaFixture)
struct Review20HLSLiveStartBoundaryTests {
    private func makeServer() throws -> Review20HTTPFixture {
        let first = try review20FirstSegment()
        let third = try review20Segment("pts-short-jump-av-second.ts")
        let second = try review20Segment("pts-forward-av-second.ts")
        return try Review20HTTPFixture { target, _ in
            switch target {
            case "/live.m3u8":
                // Four 7 s segments; the tag before segment 4 is at playlist
                // position 21. The default -3 live start begins at segment 2
                // (position 7), so the boundary is 14 s into playback.
                let manifest = review20MediaPlaylist(
                    segments: ["first.ts", "first.ts", "third.ts", "second.ts"],
                    discontinuityBefore: 3, playlistType: "EVENT", endList: false
                )
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(manifest.utf8))
            case "/first.ts": return .init(status: 200, type: "video/mp2t", body: first)
            case "/third.ts": return .init(status: 200, type: "video/mp2t", body: third)
            case "/second.ts": return .init(status: 200, type: "video/mp2t", body: second)
            default: return .init(status: 404)
            }
        }
    }

    @Test func defaultNegativeLiveStartKeepsTheRelativeBoundary() async throws {
        let server = try makeServer()
        defer { server.stop() }
        let frames = try await review20Render(try await server.url("/live.m3u8"),
                                              options: review20EventOptions())
        // Boundary at 14 s after the first presented frame (raw origin 1.4).
        review20ExpectPostJumpPresented(frames, lower: 15.0, upper: 16.2)
    }

    /// A positive `live_start_index` selects the zero-based segment: 1 is the
    /// second segment. The old `max(count + index, 0)` math picked the last.
    @Test func positiveLiveStartSelectsTheSecondSegment() async throws {
        let first = try review20FirstSegment()
        let third = try review20Segment("pts-short-jump-av-second.ts")
        let second = try review20Segment("pts-forward-av-second.ts")
        let manifest = review20MediaPlaylist(
            segments: ["first.ts", "first.ts", "third.ts", "second.ts", "second.ts"],
            discontinuityBefore: 3, playlistType: "EVENT", endList: false
        )
        let server = try Review20HTTPFixture { target, _ in
            switch target {
            case "/live.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(manifest.utf8))
            case "/first.ts": return .init(status: 200, type: "video/mp2t", body: first)
            case "/third.ts": return .init(status: 200, type: "video/mp2t", body: third)
            case "/second.ts": return .init(status: 200, type: "video/mp2t", body: second)
            default: return .init(status: 404)
            }
        }
        defer { server.stop() }

        let options = review20EventOptions()
        options.formatContextOptions["live_start_index"] = "1"
        let frames = try await review20Render(try await server.url("/live.m3u8"), options: options)
        review20ExpectPostJumpPresented(frames, lower: 15.0, upper: 16.2)
    }
}
