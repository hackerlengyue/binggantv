import AppKit
import AVFoundation
import AVKit
import Libavformat
import Metal
import Network
import os
import QuartzCore
import Testing
import VideoToolbox
@testable import KSPlayer

private func fixture(_ name: String) -> URL {
    URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
}

private final class ShortVODEndItem: AVPlayerItem {
    private let unbufferedTicks: Int64

    init(unbufferedTicks: Int64) {
        self.unbufferedTicks = unbufferedTicks
        super.init(asset: AVMutableComposition(), automaticallyLoadedAssetKeys: nil)
    }

    override var duration: CMTime { CMTime(value: 1800, timescale: 600) }
    override func currentTime() -> CMTime { duration }
    override var loadedTimeRanges: [NSValue] {
        let loadedEnd = duration - CMTime(value: unbufferedTicks, timescale: 600)
        return [NSValue(timeRange: CMTimeRange(start: .zero, end: loadedEnd))]
    }
}

private final class SourceProbe: MEPlayerDelegate {
    private let lock = NSLock()
    private var opened = false
    private var completed = 0
    private var failure: NSError?
    private var adaptations = 0
    private var capacityPublications = 0
    private let openGate: DispatchSemaphore?
    var isOpen: Bool { lock.withLock { opened } }
    var isFinished: Bool { completions > 0 }
    var completions: Int { lock.withLock { completed } }
    var error: NSError? { lock.withLock { failure } }
    var bitrateChanges: Int { lock.withLock { adaptations } }
    var loadingChanges: Int { lock.withLock { capacityPublications } }
    @MainActor var checkPendingVideoFrame: (() -> Bool)?

    init(holdOpen: Bool = false) {
        openGate = holdOpen ? DispatchSemaphore(value: 0) : nil
    }

    func releaseOpen() { openGate?.signal() }

    func sourceDidOpened(_ item: MEPlayerItem) {
        lock.withLock { opened = true }
        _ = openGate?.wait(timeout: .now() + 30)
    }
    func sourceDidFinished(_: MEPlayerItem) { lock.withLock { completed += 1 } }
    @MainActor func hasPendingVideoFrame(for _: MEPlayerItem) -> Bool { checkPendingVideoFrame?() ?? false }
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { lock.withLock { failure = error } }
    func sourceDidChange(_: MEPlayerItem, loadingState: LoadingState) {
        lock.withLock { capacityPublications += 1 }
    }
    func sourceDidChange(oldBitRate: Int64, newBitrate: Int64) { lock.withLock { adaptations += 1 } }
}

private final class AdaptationOptions: KSOptions {
    var shouldAdapt = false

    override func adaptable(state: VideoAdaptationState?) -> (Int64, Int64)? {
        guard shouldAdapt, let state, let current = state.bitRateStates.last?.bitRate,
              let target = state.bitRates.first(where: { $0 != current }) else { return nil }
        shouldAdapt = false
        return (current, target)
    }
}

private final class PreviewOutputOptions: KSOptions {
    var useMetal = false
    var rejectDarForWidth: CGFloat?

    override func isUseDisplayLayer() -> Bool { !useMetal }

    override func customizeDar(sar: CGSize, par: CGSize) -> CGSize? {
        par.width == rejectDarForWidth ? .zero : nil
    }
}

private final class StartupBufferOptions: KSOptions {
    var allowStartup = false
    private(set) var reachedPlayableEOF = false

    override func playable(capacitys: [CapacityProtocol], isFirst: Bool, isSeek: Bool) -> LoadingState {
        let state = super.playable(capacitys: capacitys, isFirst: isFirst, isSeek: isSeek)
        if allowStartup {
            reachedPlayableEOF = reachedPlayableEOF || (state.isEndOfFile && state.isPlayable)
            return state
        }
        return LoadingState(loadedTime: state.loadedTime, progress: state.progress, packetCount: state.packetCount,
                            frameCount: state.frameCount, isEndOfFile: state.isEndOfFile, isPlayable: false,
                            isFirst: state.isFirst, isSeek: state.isSeek, isStarved: state.isStarved)
    }
}

@MainActor
private final class LayerStateRecorder: KSPlayerLayerDelegate {
    var states = [KSPlayerState]()
    func player(layer _: KSPlayerLayer, state: KSPlayerState) { states.append(state) }
    func player(layer _: KSPlayerLayer, currentTime _: TimeInterval, totalTime _: TimeInterval) {}
    func player(layer _: KSPlayerLayer, finish _: Error?) {}
    func player(layer _: KSPlayerLayer, bufferedCount _: Int, consumeTime _: TimeInterval) {}
}

private final class SeekGatedInput: AbstractAVIOContext {
    let seekEntered = DispatchSemaphore(value: 0)
    let releaseSeek = DispatchSemaphore(value: 0)
    private let bytes: Data
    private let gate = NSLock()
    private var blocksNextSeek = false
    private var position = 0

    init(bytes: Data) {
        self.bytes = bytes
        super.init(bufferSize: 256)
    }

    func blockNextSeek() { gate.withLock { blocksNextSeek = true } }

    override func read(buffer: UnsafePointer<UInt8>?, size: Int32) -> Int32 {
        let count = min(Int(size), bytes.count - position)
        guard let buffer, count > 0 else { return AVError.eof.code }
        bytes.withUnsafeBytes { raw in
            UnsafeMutableRawPointer(mutating: buffer).copyMemory(from: raw.baseAddress! + position, byteCount: count)
        }
        position += count
        return Int32(count)
    }

    override func seek(offset: Int64, whence: Int32) -> Int64 {
        let target = offset + (whence == SEEK_CUR ? Int64(position) : whence == SEEK_END ? Int64(bytes.count) : 0)
        guard target >= 0, target <= bytes.count else { return -1 }
        let shouldBlock = gate.withLock {
            let armed = blocksNextSeek
            blocksNextSeek = false
            return armed
        }
        if shouldBlock {
            seekEntered.signal()
            _ = releaseSeek.wait(timeout: .now() + 30)
        }
        position = Int(target)
        return target
    }

    override func fileSize() -> Int64 { Int64(bytes.count) }
}

private final class SeekGatedOptions: KSOptions {
    let input: SeekGatedInput

    init(input: SeekGatedInput) {
        self.input = input
        super.init()
    }

    override func process(url: URL) -> AbstractAVIOContext? { input }
}

private final class BufferedSegmentOptions: KSOptions {
    private let bufferedVideo = OSAllocatedUnfairLock(initialState: 0)
    var videoFrameCount: Int { bufferedVideo.withLock { $0 } }

    override func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive _: Bool) -> UInt8 { 128 }
    override func audioFrameMaxCount(fps _: Float, channelCount _: Int) -> UInt8 { 128 }

    override func playable(capacitys: [CapacityProtocol], isFirst: Bool, isSeek: Bool) -> LoadingState {
        bufferedVideo.withLock { $0 = capacitys.first { $0.mediaType == .video }?.frameCount ?? 0 }
        return super.playable(capacitys: capacitys, isFirst: isFirst, isSeek: isSeek)
    }
}

private final class CapacitySampleOptions: KSOptions {
    var onSample: (() -> Void)?
    private(set) var sawSeekSample = false

    override func playable(capacitys: [CapacityProtocol], isFirst: Bool, isSeek: Bool) -> LoadingState {
        sawSeekSample = sawSeekSample || isSeek
        onSample?()
        return LoadingState(loadedTime: 0, progress: 100, packetCount: 0, frameCount: 0,
                            isEndOfFile: false, isPlayable: true, isFirst: isFirst, isSeek: isSeek, isStarved: false)
    }
}

private final class QueuedVideoSource: OutputRenderSourceDelegate {
    var frames: [VideoVTBFrame] = []
    private(set) var clockUpdates = [CMTime]()
    func getVideoOutputRender(force: Bool) -> VideoVTBFrame? {
        frames.isEmpty ? nil : frames.removeFirst()
    }
    func getAudioOutputRender() -> AudioFrame? { nil }
    func setAudio(time: CMTime, position: Int64) {}
    func setVideo(time: CMTime, position: Int64) { clockUpdates.append(time) }
}

private final class DrawableGate: @unchecked Sendable {
    let release = DispatchSemaphore(value: 0)
    private let lock = NSLock()
    private var entries = [Bool]()
    private var inFlight = 0
    private var peakInFlight = 0
    private let failedAttempts: Int
    var mainThreadAttempts: [Bool] { lock.withLock { entries } }

    init(failedAttempts: Int = 3) {
        self.failedAttempts = failedAttempts
    }

    func acquire(_ layer: CAMetalLayer) -> CAMetalDrawable? {
        let attempt = lock.withLock {
            entries.append(Thread.isMainThread)
            inFlight += 1
            peakInFlight = max(peakInFlight, inFlight)
            return entries.count
        }
        defer { lock.withLock { inFlight -= 1 } }
        if attempt <= failedAttempts {
            if attempt == 1 {
                _ = release.wait(timeout: .now() + 5)
            }
            return nil
        }
        return layer.nextDrawable()
    }

    func expectSerialOffMainRetries() {
        let (attempts, peak) = lock.withLock { (entries, peakInFlight) }
        #expect(attempts.count > failedAttempts)
        #expect(attempts.allSatisfy { !$0 })
        #expect(peak == 1)
    }
}

private final class PlaybackHTTPFixture {
    struct Response {
        let status: Int
        var type = "text/plain"
        var body = Data()
        var headers: [String: String] = [:]
    }

    private let queue = DispatchQueue(label: "PlaybackHTTPFixture")
    private let listener: NWListener
    private let respond: (String, [String: String]) -> Response

    convenience init(respond: @escaping (String) -> Response) throws {
        try self.init(handleRequest: { path, _ in respond(path) })
    }

    init(handleRequest: @escaping (String, [String: String]) -> Response) throws {
        self.respond = handleRequest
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
            let rawHead = String(decoding: request, as: UTF8.self)
            guard rawHead.contains("\r\n\r\n") else {
                if done || request.count > 16384 {
                    connection.cancel()
                } else {
                    self.receive(connection, buffered: request)
                }
                return
            }
            let lines = rawHead.components(separatedBy: "\r\n")
            let startLine = lines[0].split(separator: " ")
            guard startLine.count >= 2 else { connection.cancel(); return }
            var requestHeaders = [String: String]()
            for line in lines.dropFirst() {
                if line.isEmpty { break }
                if let colon = line.firstIndex(of: ":") {
                    let name = line[..<colon].trimmingCharacters(in: .whitespaces).lowercased()
                    let value = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
                    requestHeaders[name] = value
                }
            }
            let response = self.respond(String(startLine[1]), requestHeaders)
            var extraHeaders = ""
            for (name, value) in response.headers {
                extraHeaders.append("\(name): \(value)\r\n")
            }
            let head = "HTTP/1.1 \(response.status) Fixture\r\nContent-Type: \(response.type)\r\n\(extraHeaders)Content-Length: \(response.body.count)\r\nConnection: close\r\n\r\n"
            let body = startLine[0] == "HEAD" ? Data() : response.body
            connection.send(content: Data(head.utf8) + body, completion: .contentProcessed { _ in connection.cancel() })
        }
    }
}

@MainActor
private final class LayerProbe: KSPlayerLayerDelegate {
    var error: Error?
    func player(layer: KSPlayerLayer, finish error: Error?) { self.error = error }
    func player(layer: KSPlayerLayer, state: KSPlayerState) {}
    func player(layer: KSPlayerLayer, currentTime: TimeInterval, totalTime: TimeInterval) {}
    func player(layer: KSPlayerLayer, bufferedCount: Int, consumeTime: TimeInterval) {}
}

@MainActor
@Suite(.mediaFixture)
struct PlaybackCorrectnessTests {
    @Test func fallbackAudioSelectionPrefersThePlayableContainerDefault() {
        #expect(fallbackAudioTrackIndex([(true, false, false), (true, true, true)]) == nil)
        #expect(fallbackAudioTrackIndex([(true, false, false), (true, false, true)]) == 1)
        #expect(fallbackAudioTrackIndex([(false, true, true), (true, false, false)]) == 1)
        #expect(fallbackAudioTrackIndex([(false, false, true)]) == nil)
    }

    @Test func avPlayerPreservesTheSecondContainerAudioTrack() async throws {
        let engine = KSAVPlayer(url: fixture("variants.mp4"), options: KSOptions())
        defer { engine.shutdown() }
        // Disable OS-locale automatic selection so AVPlayer uses the container's
        // default ("deu") on en_US CI runners too, exercising preservation of the 2nd track.
        engine.player.appliesMediaSelectionCriteriaAutomatically = false
        engine.prepareToPlay()
        try await eventually { engine.isReadyToPlay }
        let tracks = engine.tracks(mediaType: .audio)
        #expect(tracks.count == 2)
        #expect(tracks.filter(\.isEnabled).map(\.languageCode) == ["deu"])
        let english = try #require(tracks.first(where: { $0.languageCode == "eng" }))
        engine.select(track: english)
        #expect(tracks.filter(\.isEnabled).map(\.trackID) == [english.trackID])
    }

    @Test func avPlayerKeepsOnlyOneEnabledUngroupedMP4AudioTrack() async throws {
        // Both audio track headers mark the track enabled and use alternate_group 0.
        let url = fixture("ungrouped-audio.mp4")
        let asset = AVURLAsset(url: url)
        let assetTracks = try await asset.loadTracks(withMediaType: .audio)
        try #require(assetTracks.count == 2)
        for track in assetTracks {
            let enabled = try await track.load(.isEnabled)
            try #require(enabled)
        }

        let engine = KSAVPlayer(url: url, options: KSOptions())
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await eventually { engine.isReadyToPlay }
        let tracks = engine.tracks(mediaType: .audio)
        try #require(tracks.count == 2)
        let result = tracks.filter(\.isEnabled)
        #expect(result.map(\.trackID) == [tracks[0].trackID])
    }

    @Test func avPlayerListsAndSelectsHLSAudibleRenditions() async throws {
        let muxed = try Data(contentsOf: fixture("muxed.ts"))
        let german = try Data(contentsOf: fixture("german.ts"))
        let master = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="languages",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES
        #EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="languages",NAME="German",LANGUAGE="de",DEFAULT=NO,AUTOSELECT=YES,URI="german.m3u8"
        #EXT-X-STREAM-INF:BANDWIDTH=140000,CODECS="avc1.42c00a,mp4a.40.2",RESOLUTION=32x32,AUDIO="languages"
        muxed.m3u8

        """
        func playlist(_ segment: String) -> Data {
            Data("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.1,\n\(segment)\n#EXT-X-ENDLIST\n".utf8)
        }
        let server = try PlaybackHTTPFixture { path in
            let m3u8 = "application/vnd.apple.mpegurl"
            switch path {
            case "/master.m3u8": return .init(status: 200, type: m3u8, body: Data(master.utf8))
            case "/muxed.m3u8": return .init(status: 200, type: m3u8, body: playlist("muxed.ts"))
            case "/german.m3u8": return .init(status: 200, type: m3u8, body: playlist("german.ts"))
            case "/muxed.ts": return .init(status: 200, type: "video/mp2t", body: muxed)
            case "/german.ts": return .init(status: 200, type: "video/mp2t", body: german)
            default: return .init(status: 404)
            }
        }
        defer { server.stop() }
        let engine = KSAVPlayer(url: try await server.url("/master.m3u8"), options: KSOptions())
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await eventually { engine.isReadyToPlay }
        let tracks = engine.tracks(mediaType: .audio)
        #expect(Set(tracks.compactMap(\.languageCode)) == ["en", "de"])
        #expect(Set(tracks.map(\.trackID)).count == 2)
        let english = try #require(tracks.first { $0.languageCode == "en" })
        let germanTrack = try #require(tracks.first { $0.languageCode == "de" })
        engine.select(track: english)
        engine.play()
        try await eventually { english.isEnabled && english.audioStreamBasicDescription?.mSampleRate == 16_000 }
        #expect(english.audioStreamBasicDescription?.mChannelsPerFrame == 1)

        engine.select(track: germanTrack)
        try await eventually { germanTrack.isEnabled && !english.isEnabled }
        try await eventually { germanTrack.audioStreamBasicDescription?.mSampleRate == 48_000 }
        #expect(germanTrack.mediaSubType == .mpeg4AAC)
        #expect(germanTrack.audioStreamBasicDescription?.mChannelsPerFrame == 2)
        #expect(english.audioStreamBasicDescription == nil)
    }

    @Test(arguments: [false, true], [401, 403, 404, 410])
    func loopbackHTTPErrorsKeepTheirStatusAndSkipFallback(useAVPlayer: Bool, status: Int) async throws {
        let server = try PlaybackHTTPFixture { _ in .init(status: status) }
        defer { server.stop() }
        let options = KSOptions()
        options.registerRemoteControll = false
        options.firstPlayerTypeOverride = useAVPlayer ? KSAVPlayer.self : KSMEPlayer.self
        options.secondPlayerTypeOverride = useAVPlayer ? KSMEPlayer.self : KSAVPlayer.self
        let probe = LayerProbe()
        let layer = KSPlayerLayer(url: try await server.url("/unavailable.m3u8"), isAutoPlay: true,
                                  options: options, delegate: probe)
        defer { layer.stop() }
        let primary = layer.player
        try await eventually { layer.state == .error }
        let error = try #require(probe.error)
        #expect(ObjectIdentifier(layer.player) == ObjectIdentifier(primary))
        #expect(PlaybackHTTPError.statusCode(for: error, item: (primary as? KSAVPlayer)?.player.currentItem) == status)
    }

    @Test func hlsVODSeeksWithoutHTTPByteRanges() async throws {
        let segment = try Data(contentsOf: fixture("muxed.ts"))
        let playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.064,\nmuxed.ts\n#EXT-X-ENDLIST\n"
        let server = try PlaybackHTTPFixture { path in
            switch path {
            case "/vod.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(playlist.utf8))
            case "/muxed.ts":
                return .init(status: 200, type: "video/mp2t", body: segment)
            default:
                return .init(status: 404)
            }
        }
        defer { server.stop() }
        let options = KSOptions()
        options.registerRemoteControll = false
        options.firstPlayerTypeOverride = KSMEPlayer.self
        options.disableFallbackPlayer = true
        options.hardwareDecode = false
        let layer = KSPlayerLayer(url: try await server.url("/vod.m3u8"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        layer.prepareToPlay()
        try await eventually { layer.player.isReadyToPlay }
        #expect(layer.player.seekable)

        var result: Bool?
        layer.seek(time: 0.5, autoPlay: false) { result = $0 }
        try await eventually { result != nil }
        #expect(result == true)
        #expect(!layer.player.isPlaying)
    }

    @Test(arguments: [false, true])
    func synchronizedVideoCrossesAnHLSTimestampResetAfterSeek(syncDecode: Bool) async throws {
        try await checkHLSSeekAcrossTimestampReset(syncDecode: syncDecode, withAudio: true, synchronized: true)
    }

    @Test(arguments: [false, true])
    func directSeekIntoHLSTimestampResetProducesPreviewAndPlayback(syncDecode: Bool) async throws {
        let server = try makeTimestampResetPlaylist(withAudio: true)
        defer { server.stop() }
        let options = BufferedSegmentOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecode
        options.syncDecodeAudio = syncDecode
        let item = MEPlayerItem(url: try await server.url("/vod.m3u8"), options: options)
        let probe = SourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            probe.releaseOpen()
            item.shutdown()
        }
        item.prepareToPlay()
        try await eventually("HLS open before the first read") { probe.isOpen }
        // The fixture's first audio sample starts at 1.536 seconds.
        let target = 11.536
        var sought: Bool?
        item.seek(time: 10, discardPreroll: true) { sought = $0 }
        probe.releaseOpen()
        try await eventually("seek into second HLS segment") { sought != nil }
        try #require(sought == true)
        try await eventually("preview or demux EOF") { item.nextVideoPreviewFrame != nil || item.hasExhaustedVideoFrames }
        let preview = try #require(item.nextVideoPreviewFrame)
        item.discardVideoPreviewFrame(preview)
        var playback: VideoVTBFrame?
        try await eventually("playback after the preview") {
            playback = item.getVideoOutputRender(force: true)
            return playback != nil
        }
        let playbackTime = try #require(playback).presentationTime
        var audio: AudioFrame?
        try await eventually("audio in the seek segment") {
            audio = item.getAudioOutputRender()
            return audio != nil
        }
        let audioTime = try #require(audio).presentationTime.seconds
        #expect(preview.presentationOffset.seconds == 7)
        #expect(preview.presentationTime.seconds >= target)
        #expect(preview.presentationTime.seconds < target + 0.1)
        #expect(playbackTime > preview.presentationTime)
        #expect(audioTime >= target)
        #expect(audioTime < target + 0.064)
    }

    @Test(arguments: [false, true], [false, true])
    func accurateSeekKeepsFramesAcrossAnHLSTimestampReset(syncDecode: Bool, withAudio: Bool) async throws {
        try await checkHLSSeekAcrossTimestampReset(syncDecode: syncDecode, withAudio: withAudio, synchronized: false)
    }

    private func makeTimestampResetPlaylist(withAudio: Bool) throws -> PlaybackHTTPFixture {
        // Each seven-second segment starts with the same PTS and contains B-frames.
        // With audio, the first segment's AAC ends before the seek target and
        // the second starts over and contains four seconds of AAC.
        let firstSegment = try Data(contentsOf: fixture(withAudio ? "pts-reset-av-first.ts" : "pts-reset-segment.ts"))
        let secondSegment = withAudio ? try Data(contentsOf: fixture("pts-reset-av-second.ts")) : firstSegment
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
        return try PlaybackHTTPFixture { path in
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

    private func checkHLSSeekAcrossTimestampReset(syncDecode: Bool, withAudio: Bool, synchronized: Bool) async throws {
        let server = try makeTimestampResetPlaylist(withAudio: withAudio)
        defer { server.stop() }
        let options = BufferedSegmentOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecode
        options.syncDecodeAudio = syncDecode
        let item = MEPlayerItem(url: try await server.url("/vod.m3u8"), options: options)
        let probe = SourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            probe.releaseOpen()
            item.shutdown()
        }
        item.prepareToPlay()
        try await eventually("HLS open") { probe.isOpen }
        var sought: Bool?
        item.seek(time: 5, discardPreroll: true) { sought = $0 }
        probe.releaseOpen()
        try await eventually("HLS seek") { sought != nil }
        try #require(sought == true)

        // Keep both segments queued simultaneously to exercise the render
        // queue's ordering independently of decoder and consumer timing.
        try await eventually("both HLS segments buffered") { options.videoFrameCount == 90 }
        if synchronized {
            let audio = try #require(item.getAudioOutputRender())
            #expect(audio.seconds == 1.536)
            item.setAudio(time: audio.presentationTime, position: audio.position)
            // Keep the clock pinned at the reset for the first render tick:
            // the old tail cannot wait for the raw PTS to catch up.
            let first = try #require(item.getVideoOutputRender(force: false))
            #expect(first.seconds == 6.6)
            item.setVideo(time: first.presentationTime, position: first.position)
            var tail = [first.seconds]
            var resetFrame: VideoVTBFrame?
            while let frame = item.getVideoOutputRender(force: false) {
                if frame.seconds < first.seconds {
                    resetFrame = frame
                    break
                }
                tail.append(frame.seconds)
                item.setVideo(time: frame.presentationTime, position: frame.position)
            }
            #expect(tail == tail.sorted())
            #expect(tail.last == 8.5)

            let nextAudio = try #require(item.getAudioOutputRender())
            item.setAudio(time: nextAudio.presentationTime, position: nextAudio.position)
            let firstResetFrame = try #require(resetFrame ?? item.getVideoOutputRender(force: false))
            #expect(firstResetFrame.seconds == 1.6)
            #expect(firstResetFrame.presentationTime.seconds > audio.presentationTime.seconds)
            return
        }
        var times = [TimeInterval]()
        var audioTimes = [TimeInterval]()
        try await eventually("both HLS segments drained") {
            while let frame = item.getVideoOutputRender(force: true) { times.append(frame.seconds) }
            while let frame = item.getAudioOutputRender() { audioTimes.append(frame.seconds) }
            return probe.isFinished
        }
        #expect(times.count == 90)
        #expect(times.filter { $0 < 6.6 }.count == 50)
        let firstSegmentTimes = Array(times.prefix(20))
        let secondSegmentTimes = Array(times.dropFirst(20))
        #expect(firstSegmentTimes.allSatisfy { $0 >= 6.6 })
        #expect(firstSegmentTimes == firstSegmentTimes.sorted())
        #expect(secondSegmentTimes == secondSegmentTimes.sorted())
        if withAudio {
            // One AAC frame per 1024 samples at 16 kHz, including encoder
            // priming. A larger count would include audio from the old epoch.
            #expect(audioTimes.count == 64)
            #expect(audioTimes.first == 1.536)
        }
    }

    @Test func codecEOFStopsWhenPendingFrameCallbackStartsASeek() async throws {
        let options = KSOptions()
        options.hardwareDecode = false
        let item = MEPlayerItem(url: fixture("silent.mp4"), options: options)
        let probe = SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        var sought: Bool?
        probe.checkPendingVideoFrame = {
            probe.checkPendingVideoFrame = nil
            item.seek(time: 1) { sought = $0 }
            return false
        }
        item.prepareToPlay()
        try await eventually("seek from drained codec callback") {
            while item.getVideoOutputRender(force: true) != nil {}
            return sought != nil
        }
        #expect(sought == true)
        #expect(!probe.isFinished)
    }

    @Test func queuedCodecEOFCannotFinishDuringASeekBeforeTheWorkerFlushes() async throws {
        // MPEG-TS performs byte seeking inside avformat_seek_file, before
        // the worker can flush the drained codecs.
        let url = fixture("pts-reset-segment.ts")
        let input = SeekGatedInput(bytes: try Data(contentsOf: url))
        let options = SeekGatedOptions(input: input)
        options.hardwareDecode = false
        let item = MEPlayerItem(url: url, options: options)
        let probe = SourceProbe()
        item.delegate = probe
        defer {
            input.releaseSeek.signal()
            item.shutdown()
        }
        item.prepareToPlay()
        try await eventually("initial codec EOF") {
            while let frame = item.getVideoOutputRender(force: true) {
                item.setVideo(time: frame.cmtime, position: frame.position)
            }
            return probe.isFinished
        }
        let initialCompletions = probe.completions

        // Keep the old codec queues drained while the demuxer's seek is held.
        #expect(item.getVideoOutputRender(force: true) == nil)
        input.blockNextSeek()
        var sought: Bool?
        item.seek(time: 0) { sought = $0 }
        try await eventually("blocked demux seek") { input.seekEntered.wait(timeout: .now()) == .success }
        try #require(item.currentPlaybackTime > 5)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(sought == nil)
        #expect(probe.completions == initialCompletions)
        input.releaseSeek.signal()
        try await eventually("seek completed") { sought != nil }
        #expect(sought == true)
    }

    @Test func staleCapacitySampleCannotClearTheNewSeekBufferingFlag() async throws {
        let options = CapacitySampleOptions()
        options.hardwareDecode = false
        let item = MEPlayerItem(url: fixture("long-gop-video-only.mp4"), options: options)
        let probe = SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()
        try await eventually("open video") { probe.isOpen && item.seekable }

        let oldPublications = probe.loadingChanges
        var sought: Bool?
        options.onSample = {
            options.onSample = nil
            item.seek(time: 2) { sought = $0 }
        }
        item.codecDidChangeCapacity()
        #expect(probe.loadingChanges == oldPublications)
        try await eventually("a capacity sample for the new seek") { sought != nil && options.sawSeekSample }
        #expect(sought == true)
    }

    @Test func emptyHLSPlaylistReportsOpenFailure() async throws {
        // A master playlist that ends before listing a variant makes this
        // FFmpeg build return AVERROR_EOF from avformat_open_input.
        let playlist = Data("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=140000\n".utf8)
        let server = try PlaybackHTTPFixture { _ in
            .init(status: 200, type: "application/vnd.apple.mpegurl", body: playlist)
        }
        defer { server.stop() }
        let item = MEPlayerItem(url: try await server.url("/empty.m3u8"), options: KSOptions())
        let probe = SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()
        try await eventually { probe.error != nil || probe.isFinished }
        let error = try #require(probe.error)
        #expect(error.code == KSPlayerErrorCode.formatOpenInput.rawValue)
        #expect((error.userInfo[NSUnderlyingErrorKey] as? KSPlayer.AVError)?.code == AVError.eof.code)
        #expect(!probe.isOpen)
        #expect(!probe.isFinished)
    }

    @Test func localHLSEventPlaylistCanSeekWithLoopingAndUnknownDuration() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        try FileManager.default.copyItem(at: fixture("muxed.ts"), to: directory.appendingPathComponent("segment.ts"))
        let url = directory.appendingPathComponent("event.m3u8")
        let playlist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:2
        #EXT-X-PLAYLIST-TYPE:EVENT
        #EXTINF:1.1,
        segment.ts
        #EXTINF:1.1,
        segment.ts

        """
        try playlist.write(to: url, atomically: true, encoding: .utf8)

        let options = KSOptions()
        options.maxAnalyzeDuration = 300_000
        let item = MEPlayerItem(url: url, options: options)
        let probe = SourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }
        item.prepareToPlay()
        try await eventually("HLS EVENT open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(options.formatName == "hls")
        #expect(item.duration == 0)
        #expect(item.seekable)

        let loopOptions = StartupBufferOptions()
        loopOptions.maxAnalyzeDuration = 300_000
        loopOptions.isLoopPlay = true
        let player = KSMEPlayer(url: url, options: loopOptions)
        defer { player.shutdown() }
        player.prepareToPlay()
        try await eventually("looping HLS EVENT open") { player.isReadyToPlay }
        try #require(player.duration == 0)
        try #require(player.seekable)
        player.pause()
        let result = await withCheckedContinuation { continuation in
            player.seek(time: 0.5) { continuation.resume(returning: $0) }
        }
        try #require(result)
        #expect(player.currentPlaybackTime == 0.5)
        // Withhold the first playable update until the explicit seek and
        // playlist change, so the original startup alignment would run here.
        try (playlist + "#EXT-X-ENDLIST\n").write(to: url, atomically: true, encoding: .utf8)
        loopOptions.allowStartup = true
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("buffered paused HLS seek preview") {
            loopOptions.reachedPlayableEOF && player.loadState == .playable && output.pixelBuffer != nil
        }
        #expect(player.playbackState == .paused)
        #expect(player.currentPlaybackTime == 0.5)
    }

    @Test func liveHLSBecomesSeekableWhenItsPlaylistEnds() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        try FileManager.default.copyItem(at: fixture("muxed.ts"), to: directory.appendingPathComponent("segment.ts"))
        let url = directory.appendingPathComponent("live.m3u8")
        let playlist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:2
        #EXT-X-MEDIA-SEQUENCE:0
        #EXTINF:1.1,
        segment.ts
        #EXTINF:1.1,
        segment.ts
        #EXTINF:1.1,
        segment.ts

        """
        try playlist.write(to: url, atomically: true, encoding: .utf8)

        let options = KSOptions()
        options.maxAnalyzeDuration = 300_000
        let item = MEPlayerItem(url: url, options: options)
        let probe = SourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }
        item.prepareToPlay()
        try await eventually("live HLS open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(!item.seekable)

        try (playlist + "#EXT-X-ENDLIST\n").write(to: url, atomically: true, encoding: .utf8)
        probe.releaseOpen()
        try await eventually("seekability after ENDLIST") {
            _ = item.getVideoOutputRender(force: true)
            _ = item.getAudioOutputRender()
            return item.seekable || probe.error != nil
        }
        #expect(probe.error == nil)
        #expect(item.seekable)
    }

    @Test func screenshotAcquiresCurrentFrameFromDetachedCaller() async throws {
        let player = KSMEPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { player.shutdown() }
        player.prepareToPlay()
        try await eventually("decoded screenshot frame") {
            player.isReadyToPlay && player.videoOutput?.pixelBuffer != nil
        }
        let backend: any MediaPlayerProtocol = player
        let image = await Task.detached {
            await backend.thumbnailImageAtCurrentTime()
        }.value
        let frame = try #require(image)
        #expect(frame.width > 0 && frame.height > 0)
    }

    @Test func pausedSeekPresentsFreshFrameWithoutResumingPlayback() async throws {
        let options = KSOptions()
        options.hardwareDecode = false
        options.isAccurateSeek = true
        let player = KSMEPlayer(url: fixture("silent.mp4"), options: options)
        defer { player.shutdown() }
        player.prepareToPlay()
        let output = try #require(player.videoOutput)
        try await eventually("initial paused frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        player.pause()

        for target in [1.5, 0.5] {
            let previousFrame = try #require(output.pixelBuffer)
            var result: Bool?
            player.seek(time: target) { result = $0 }
            try await eventually("seek to \(target) to complete") { result != nil }
            try #require(result == true)
            try await eventually("new frame for seek to \(target)") {
                output.pixelBuffer != nil && output.pixelBuffer !== previousFrame
            }
            #expect(player.playbackState == .paused)
            #expect(abs(player.currentPlaybackTime - target) < 0.25)
        }
    }

    @Test func defaultPausedSeekKeepsRequestedTimeWithLongGOPVideo() async throws {
        // This video-only fixture has a single keyframe at 0 s.
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: KSOptions())
        defer { player.shutdown() }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        player.pause()
        let initialFrame = try #require(output.pixelBuffer)
        let openingImage = try #require(initialFrame.cgImage()?.dataProvider?.data) as Data
        let target = 5.5
        var previewTime: TimeInterval?
        output.isDisplayLayerReady = { layer, time in
            guard layer.isReadyForMoreMediaData else { return false }
            previewTime = time.seconds
            return true
        }
        var timeAtSeekCompletion: TimeInterval?
        player.seek(time: target) { success in
            if success {
                timeAtSeekCompletion = player.currentPlaybackTime
            }
        }
        try await eventually("seek completion and new preview") {
            timeAtSeekCompletion != nil && output.pixelBuffer != nil && output.pixelBuffer !== initialFrame
        }
        #expect(timeAtSeekCompletion == target)
        #expect(player.currentPlaybackTime == target)
        #expect(player.playbackState == .paused)
        let submittedTime = try #require(previewTime)
        #expect(abs(submittedTime - target) < 0.001)
        let previewFrame = try #require(output.pixelBuffer)
        let previewImage = try #require(previewFrame.cgImage()?.dataProvider?.data) as Data
        #expect(previewImage != openingImage)

        player.play()
        // A synchronous display tick exposes the very first frame consumed
        // on resume, before later ticks can mask a rewind.
        output.readNextFrame()
        #expect(abs(player.currentPlaybackTime - submittedTime) < 0.001)
        #expect(output.pixelBuffer === previewFrame)
    }

    @Test func pausedLongGOPSeekResumesAudioAndVideoFromThePreview() async throws {
        let options = KSOptions()
        options.syncDecodeAudio = true
        options.preferredForwardBufferDuration = 0
        options.hardwareDecode = false
        options.decoderOptions["threads"] = "1"
        let player = KSMEPlayer(url: fixture("long-gop-av.mp4"), options: options)
        defer { player.shutdown() }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial A/V frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        player.pause()
        let item = try #require(output.renderSource as? MEPlayerItem)
        let target = 3.5

        var submittedTime: TimeInterval?
        output.isDisplayLayerReady = { layer, time in
            guard layer.isReadyForMoreMediaData else { return false }
            submittedTime = time.seconds
            return true
        }
        var result: Bool?
        player.seek(time: target) { result = $0 }
        try await eventually("paused A/V preview") { result != nil && submittedTime != nil }
        try #require(result == true)
        #expect(abs(try #require(submittedTime) - target) < 0.001)
        #expect(player.currentPlaybackTime == target)
        let preview = try #require(output.pixelBuffer)

        player.play()
        // Compare the clocks written by audio output and committed video frames.
        // The public playback clock may switch sources as audio starts or stalls.
        var samples: [(audio: TimeInterval, video: TimeInterval)] = []
        try await eventually("advancing audio and video clocks after seek") {
            output.renderFrame()
            let clocks = item.readClocks()
            let audio = clocks.audio.time.seconds
            let video = clocks.video.time.seconds
            guard audio > target + 0.2, video > target + 0.2, output.pixelBuffer !== preview,
                  audio > (samples.last?.audio ?? target),
                  video >= (samples.last?.video ?? target) + 0.1 else { return false }
            samples.append((audio, video))
            return samples.count == 5
        }
        let skews = samples.map { abs($0.audio - $0.video) }.sorted()
        #expect(skews[2] < 0.25, "A/V skew across resumed frames: \(skews)")
        #expect(zip(samples, samples.dropFirst()).allSatisfy { previous, next in
            next.audio > previous.audio && next.video > previous.video
        })
    }

    @Test func playSupersedingQueuedShutdownKeepsAnActiveSeek() async throws {
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: KSOptions())
        defer { player.shutdown() }
        player.prepareToPlay()
        try await eventually("seekable item") { player.isReadyToPlay && player.seekable }
        player.pause()

        var result: Bool?
        player.seek(time: 3.5) { result = $0 }
        try #require(player.playbackState == .seeking)
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            player.shutdown()
            submitted.signal()
        }
        let waitForShutdown = { submitted.wait(timeout: .now() + 2) == .success }
        try #require(waitForShutdown())
        player.play()

        try await eventually("active seek completion") { result != nil }
        #expect(result == true)
        #expect(player.playbackState == .playing)
    }

    @Test func playFromInterruptedSeekCompletionSupersedesQueuedLayerStop() async throws {
        let options = KSOptions()
        options.firstPlayerTypeOverride = KSMEPlayer.self
        options.registerRemoteControll = false
        let layer = KSPlayerLayer(url: fixture("long-gop-video-only.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let player = try #require(layer.player as? KSMEPlayer)
        layer.prepareToPlay()
        try await eventually("buffered engine") { player.seekable && player.loadState == .playable }

        var settleSeek: ((Bool) -> Void)?
        var result: Bool?
        var stateAtCompletion: MediaPlaybackState?
        player.seek(time: 5.5, performSeek: { _, _, settle in settleSeek = settle }) {
            result = $0
            stateAtCompletion = player.playbackState
            layer.play()
        }
        let settle = try #require(settleSeek)
        try #require(player.playbackState == .seeking)
        let stopSubmitted = DispatchSemaphore(value: 0)
        let box = LayerBox(layer)
        Thread.detachNewThread {
            box.layer.stop()
            stopSubmitted.signal()
        }
        let waitForStop = { stopSubmitted.wait(timeout: .now() + 2) == .success }
        try #require(waitForStop())
        // Settle on main while the worker's Stop is pending.
        settle(true)

        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(result == false)
        #expect(stateAtCompletion == .paused)
        #expect(player.playbackState == .playing)
        #expect(layer.state.isPlaying)
    }

    @Test(arguments: [false, true])
    func seekTrimsStraddlingAudioInEveryPlane(interleaved: Bool) throws {
        let format = try #require(AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: 48_000,
                                               channels: 2, interleaved: interleaved))
        let bytesPerSampleFrame = Int(format.streamDescription.pointee.mBytesPerFrame)
        let frame = AudioFrame(dataSize: 6 * bytesPerSampleFrame, audioFormat: format)
        frame.numberOfSamples = 6
        frame.timebase = Timebase(num: 1, den: 48_000)
        frame.timestamp = 48_000
        frame.duration = 6
        for (index, plane) in frame.data.enumerated() {
            let plane = try #require(plane)
            for offset in 0 ..< frame.dataSize {
                plane[offset] = UInt8(index * frame.dataSize + offset)
            }
        }

        #expect(!frame.trimSamples(before: 1 + 6.0 / 48_000))
        try #require(frame.trimSamples(before: 1 + 2.25 / 48_000))
        #expect(frame.timestamp == 48_003)
        #expect(frame.duration == 3)
        #expect(frame.numberOfSamples == 3)
        for (index, plane) in frame.data.enumerated() {
            let plane = try #require(plane)
            let firstByte = index * frame.dataSize + 3 * bytesPerSampleFrame
            let expected = (firstByte ..< firstByte + 3 * bytesPerSampleFrame).map(UInt8.init)
            #expect(Array(UnsafeBufferPointer(start: plane, count: expected.count)) == expected)
        }
    }

    @Test func seekTrimsAudioAtSampleResolutionWithMillisecondTimestamps() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let frame = AudioFrame(dataSize: 1024 * MemoryLayout<Float>.size, audioFormat: format)
        frame.numberOfSamples = 1024
        frame.timebase = Timebase(num: 1, den: 1_000)
        frame.timestamp = 123
        frame.duration = 21
        let samples = try #require(frame.data.first ?? nil)
        samples.withMemoryRebound(to: Float.self, capacity: 1024) { plane in
            for index in 0 ..< 1024 { plane[index] = Float(index) }
        }

        try #require(frame.trimSamples(before: 0.1335))
        #expect(frame.numberOfSamples == 520)
        #expect(CMTimeCompare(frame.cmtime, CMTime(value: 6_408, timescale: 48_000)) == 0)
        #expect(CMTimeCompare(frame.timebase.cmtime(for: frame.duration), CMTime(value: 520, timescale: 48_000)) == 0)
        #expect(frame.toFloat() == [ContiguousArray((504 ..< 1024).map(Float.init))])
        let pcm = try #require(frame.toPCMBuffer())
        #expect(pcm.floatChannelData?[0][0] == 504)
    }

    @Test(.enabled(if: VTIsHardwareDecodeSupported(kCMVideoCodecType_H264)))
    func asynchronousH264SeekNeverQueuesFramesBeforeTheTarget() async throws {
        let options = KSOptions()
        options.hardwareDecode = true
        options.asynchronousDecompression = true
        let player = KSMEPlayer(url: fixture("long-gop-av.mp4"), options: options)
        defer { player.shutdown() }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial H.264 frame") { player.isReadyToPlay && output.pixelBuffer != nil }
        try #require(player.isHardwareDecoding)
        output.isDisplayLayerReady = { _, _ in false }
        let item = try #require(output.renderSource as? MEPlayerItem)

        let target = 5.25
        var result: Bool?
        player.seek(time: target) { result = $0 }
        try await eventually("completed H.264 seek") { result != nil }
        try #require(result == true)
        var frameCount = 0
        try await eventually("H.264 frames following the seek") {
            if let frame = item.nextVideoPreviewFrame {
                #expect(frame.seconds >= target)
                _ = item.getVideoOutputRender(force: true)
                frameCount += 1
            }
            return frameCount >= 8
        }
    }

    @Test(.enabled(if: VTIsHardwareDecodeSupported(kCMVideoCodecType_H264)))
    func asynchronousH264SeekDrainsTheLastFramesAtEOF() async throws {
        let options = KSOptions()
        options.hardwareDecode = true
        options.asynchronousDecompression = true
        let item = MEPlayerItem(url: fixture("long-gop-av.mp4"), options: options)
        let probe = SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()
        try await eventually("initial H.264 frame") { item.nextVideoPreviewFrame != nil }
        try #require(item.isHardwareDecoding)
        let result = await withCheckedContinuation { continuation in
            item.seek(time: 7.75, discardPreroll: true) { continuation.resume(returning: $0) }
        }
        try #require(result)
        var timestamps: [TimeInterval] = []
        try await eventually("hardware-decoded EOF") {
            while let frame = item.getVideoOutputRender(force: true) {
                timestamps.append(frame.seconds)
            }
            while item.getAudioOutputRender() != nil {}
            return probe.isFinished
        }
        #expect(timestamps.sorted() == [7.8, 7.9])
    }

    @Test(arguments: [false, true])
    func forwardSeekCanRevisitTheOpeningKeyframe(accurate: Bool) async throws {
        let options = KSOptions()
        options.isAccurateSeek = accurate
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: options)
        defer { player.shutdown() }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial frame") { player.isReadyToPlay && output.pixelBuffer != nil }
        player.pause()

        var submittedTime: TimeInterval?
        output.isDisplayLayerReady = { layer, time in
            guard layer.isReadyForMoreMediaData else { return false }
            submittedTime = time.seconds
            return true
        }
        for target in [2.5, 4.5] {
            var result: Bool?
            submittedTime = nil
            player.seek(time: target) { result = $0 }
            try await eventually("seek to \(target)") { result != nil }
            try #require(result == true)
            try await eventually("preview at \(target)") { submittedTime != nil }
            #expect(abs(try #require(submittedTime) - target) < 0.001)
            #expect(player.currentPlaybackTime == target)
        }
    }

    @Test(arguments: [false, true])
    func pausingAnActiveLongGOPSeekPreviewsItsTarget(playDuringSeek: Bool) async throws {
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: KSOptions())
        defer { player.shutdown() }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        player.play()

        var submittedTime: TimeInterval?
        output.isDisplayLayerReady = { layer, time in
            guard layer.isReadyForMoreMediaData else { return false }
            submittedTime = time.seconds
            return true
        }
        var result: Bool?
        player.seek(time: 5.5) { result = $0 }
        try #require(player.playbackState == .seeking)
        if playDuringSeek {
            player.play()
            #expect(player.playbackState == .seeking)
        }
        player.pause()
        #expect(player.playbackState == .seeking)
        try await eventually("preview after pausing the active seek") { result != nil && submittedTime != nil }
        try #require(result == true)
        #expect(player.playbackState == .paused)
        #expect(player.currentPlaybackTime == 5.5)
        #expect(abs(try #require(submittedTime) - 5.5) < 0.001)
    }

    @Test func offMainLayerPauseReturnsWhileMainIsBusyAndYieldsToNewerPlay() async throws {
        let options = KSOptions()
        options.firstPlayerTypeOverride = KSMEPlayer.self
        options.registerRemoteControll = false
        let layer = KSPlayerLayer(url: fixture("long-gop-av.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        layer.play()
        try await eventually("playing engine") { layer.player.isReadyToPlay && layer.player.isPlaying }

        let paused = DispatchSemaphore(value: 0)
        let layerBox = LayerBox(layer)
        Thread.detachNewThread {
            layerBox.layer.pause()
            paused.signal()
        }
        let waitForWorker = { paused.wait(timeout: .now() + .milliseconds(500)) == .success }
        let returnedWhileMainWasBusy = waitForWorker()
        layer.play()
        #expect(returnedWhileMainWasBusy)
        try await Task.sleep(for: .milliseconds(250))
        #expect(layer.player.isPlaying)
        #expect(layer.state.isPlaying)
    }

    @Test(arguments: [false, true])
    func queuedOffMainPauseIsAppliedAtSeekCompletion(throughLayer: Bool) async throws {
        let options = KSOptions()
        options.firstPlayerTypeOverride = KSMEPlayer.self
        options.registerRemoteControll = false
        let layer = KSPlayerLayer(url: fixture("long-gop-video-only.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let player = try #require(layer.player as? KSMEPlayer)
        layer.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial frame") { player.isReadyToPlay && output.pixelBuffer != nil }
        layer.play()

        var submittedTime: TimeInterval?
        output.isDisplayLayerReady = { _, time in
            submittedTime = time.seconds
            return true
        }
        var result: Bool?
        var stateAtCompletion: MediaPlaybackState?
        let target = 5.5
        let complete: (Bool) -> Void = {
            result = $0
            stateAtCompletion = player.playbackState
        }
        if throughLayer {
            layer.seek(time: target, autoPlay: true, completion: complete)
        } else {
            player.seek(time: target, completion: complete)
        }
        // Keep main busy only until the pause is submitted. Demux and
        // decoding can continue independently once the test suspends.
        let pauseReturned = DispatchSemaphore(value: 0)
        let layerBox = LayerBox(layer)
        Thread.detachNewThread {
            if throughLayer {
                layerBox.layer.pause()
            } else {
                player.pause()
            }
            pauseReturned.signal()
        }
        let waitForPause = { pauseReturned.wait(timeout: .now() + 2) == .success }
        try #require(waitForPause())
        #expect(player.playbackState == .seeking)
        try await eventually("completed seek") { result != nil }
        try #require(result == true)
        try #require(stateAtCompletion == .paused)
        try await eventually("preview after queued pause") { submittedTime != nil }
        #expect(submittedTime == target)
        #expect(player.currentPlaybackTime == target)
    }

    @Test func stoppingKSMEPublishesOnlyTheCompletedTeardown() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.firstPlayerTypeOverride = KSMEPlayer.self
        options.hardwareDecode = false
        let layer = KSPlayerLayer(url: fixture("long-gop-video-only.mp4"), isAutoPlay: true, options: options)
        defer { layer.stop() }
        try await eventually("playing KSME layer") { layer.state == .bufferFinished }
        let probe = LayerStateRecorder()
        layer.delegate = probe
        layer.stop()
        #expect(probe.states == [.initialized])
        #expect(!layer.player.isReadyToPlay)
    }

    @Test func newerDirectEngineSeekRejectsAnOlderQueuedTarget() async throws {
        let options = KSOptions()
        options.hardwareDecode = false
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: options)
        defer { player.shutdown() }
        player.prepareToPlay()
        try await eventually("ready engine") { player.isReadyToPlay }

        let submitted = DispatchSemaphore(value: 0)
        var olderResult: Bool?
        var newerResult: Bool?
        Thread.detachNewThread {
            player.seek(time: 2) { olderResult = $0 }
            submitted.signal()
        }
        let waitForSubmission = { submitted.wait(timeout: .now() + 5) == .success }
        try #require(waitForSubmission())
        player.seek(time: 5.5) { newerResult = $0 }

        try await eventually("both seek completions") { olderResult != nil && newerResult != nil }
        #expect(olderResult == false)
        #expect(newerResult == true)
        #expect(player.currentPlaybackTime == 5.5)
    }

    @Test func pausePreservesQueuedEngineShutdown() async throws {
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: KSOptions())
        defer { player.shutdown() }
        player.prepareToPlay()
        try await eventually("engine ready before shutdown") { player.isReadyToPlay }
        player.play()
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            player.shutdown()
            submitted.signal()
        }
        let waitForSubmission = { submitted.wait(timeout: .now() + 2) == .success }
        try #require(waitForSubmission())
        player.pause()
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(player.playbackState == .stopped)
        #expect(!player.isReadyToPlay)
        let hasRenderSource = player.audioOutput.renderSource != nil
        #expect(!hasRenderSource)
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil))
    func pausedPreloadRetriesMetalAfterBecomingPlayable() async throws {
        let options = PreviewOutputOptions()
        options.useMetal = true
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: options)
        let gate = DrawableGate(failedAttempts: 2)
        defer {
            gate.release.signal()
            player.shutdown()
        }
        let output = try #require(player.videoOutput as? MetalPlayView)
        output.acquireMetalDrawable = gate.acquire
        player.prepareToPlay()
        player.pause()
        try await eventually("playable preload with first drawable blocked") {
            player.loadState == .playable && gate.mainThreadAttempts == [false]
        }
        #expect(output.pixelBuffer == nil)
        gate.release.signal()
        try await eventually("preload frame after drawable retry") { output.pixelBuffer != nil }
        gate.expectSerialOffMainRetries()
        #expect(player.playbackState == .paused)
    }

    @Test(arguments: [5.9, 5.95])
    func pausedSeekRetriesTheLastFrameAfterDisplayLayerBackpressure(target: TimeInterval) async throws {
        let options = KSOptions()
        options.isAccurateSeek = true
        options.hardwareDecode = false
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: options)
        defer { player.shutdown() }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        player.pause()
        let initialFrame = try #require(output.pixelBuffer)

        var rejectedAttempts = 0
        var blocked = true
        var submittedTime: TimeInterval?
        output.isDisplayLayerReady = { layer, time in
            if blocked {
                rejectedAttempts += 1
                return false
            }
            guard layer.isReadyForMoreMediaData else { return false }
            submittedTime = time.seconds
            return true
        }
        // Only the final frame reaches this target. Dropping a rejected
        // frame would leave nothing to present on the next capacity update.
        var seekSucceeded: Bool?
        player.seek(time: target) { seekSucceeded = $0 }
        try await eventually("failed preview attempts") { seekSucceeded != nil && rejectedAttempts >= 2 }
        #expect(seekSucceeded == true)
        #expect(output.pixelBuffer === initialFrame)
        #expect(abs(player.currentPlaybackTime - target) < 0.001)

        blocked = false
        try await eventually("preview after backpressure clears") {
            output.pixelBuffer != nil && output.pixelBuffer !== initialFrame
        }
        #expect(abs(player.currentPlaybackTime - target) < 0.001)
        #expect(player.playbackState == .paused)
        #expect(submittedTime == 5.9)
        if target > 5.9 {
            let item = try #require(output.renderSource as? MEPlayerItem)
            #expect(item.getVideoOutputRender(force: true) == nil)
        }
    }

    @Test(arguments: [false, true])
    func offMainControlReturnsDuringPausedPreviewSubmission(shutdown: Bool) async throws {
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: KSOptions())
        defer { player.shutdown() }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        player.pause()
        let entered = DispatchSemaphore(value: 0)
        let finished = DispatchSemaphore(value: 0)
        var transitionReturned: Bool?
        output.isDisplayLayerReady = { _, _ in
            guard transitionReturned == nil else { return true }
            Thread.detachNewThread {
                entered.signal()
                if shutdown {
                    player.shutdown()
                } else {
                    player.play()
                }
                finished.signal()
            }
            let began = entered.wait(timeout: .now() + 2) == .success
            transitionReturned = began && finished.wait(timeout: .now() + .milliseconds(500)) == .success
            return true
        }
        player.seek(time: 5.5) { _ in }
        try await eventually("serialized transition") {
            transitionReturned != nil && player.playbackState == (shutdown ? .stopped : .playing)
        }
        #expect(transitionReturned == true)
        if shutdown {
            #expect(output.pixelBuffer == nil)
        }
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil))
    func pausedSeekRetriesMetalWithoutBlockingMainOrQueueingDrawables() async throws {
        let options = PreviewOutputOptions()
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: options)
        let gate = DrawableGate()
        defer {
            gate.release.signal()
            player.shutdown()
        }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        player.pause()
        let initial = try #require(output.pixelBuffer)
        options.useMetal = true
        output.acquireMetalDrawable = gate.acquire
        var seekSucceeded: Bool?
        player.seek(time: 5.9) { seekSucceeded = $0 }
        try await eventually("blocked Metal acquisition") { !gate.mainThreadAttempts.isEmpty }
        try #require(gate.mainThreadAttempts == [false])

        // This main-actor task keeps running while the worker is blocked.
        // Several capacity updates must share the single pending acquisition.
        try await Task.sleep(for: .milliseconds(200))
        #expect(gate.mainThreadAttempts == [false])
        #expect(seekSucceeded == true)
        #expect(output.pixelBuffer === initial)
        #expect(abs(player.currentPlaybackTime - 5.9) < 0.001)

        gate.release.signal()
        try await eventually("Metal preview after rejected acquisitions") { output.pixelBuffer !== initial }
        gate.expectSerialOffMainRetries()
        #expect(output.pixelBuffer != nil)
        #expect(player.playbackState == .paused)
        #expect(abs(player.currentPlaybackTime - 5.9) < 0.001)
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil))
    func resumingDuringMetalPreviewBackpressureRetainsTheLastFrame() async throws {
        let options = PreviewOutputOptions()
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: options)
        let gate = DrawableGate()
        defer {
            gate.release.signal()
            player.shutdown()
        }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial display-layer frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        player.pause()
        let initial = try #require(output.pixelBuffer)
        options.useMetal = true
        output.acquireMetalDrawable = gate.acquire
        let target = 5.9
        var result: Bool?
        player.seek(time: target) { result = $0 }
        try await eventually("blocked final-frame preview") { !gate.mainThreadAttempts.isEmpty }
        try #require(result == true)
        let item = try #require(output.renderSource as? MEPlayerItem)
        let lastFrame = try #require(item.nextVideoPreviewFrame?.corePixelBuffer)

        player.play()
        output.readNextFrame()
        #expect(output.pixelBuffer === initial)
        #expect(abs(player.currentPlaybackTime - target) < 0.001)
        gate.release.signal()
        try await eventually("last playback frame submitted after backpressure") {
            output.readNextFrame()
            return output.pixelBuffer === lastFrame
        }
        gate.expectSerialOffMainRetries()
        #expect(abs(player.currentPlaybackTime - 5.9) < 0.001)
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil))
    func audioEOFWaitsForTheLastMetalPlaybackFrame() async throws {
        let options = PreviewOutputOptions()
        options.hardwareDecode = false
        let player = KSMEPlayer(url: fixture("long-gop-av.mp4"), options: options)
        let gate = DrawableGate()
        defer {
            gate.release.signal()
            player.shutdown()
        }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial frame") { player.isReadyToPlay && output.pixelBuffer != nil }
        let item = try #require(output.renderSource as? MEPlayerItem)
        player.pause()
        // Seek the item directly so the final frame is submitted by regular
        // playback rather than by the paused preview path.
        let sought = await withCheckedContinuation { continuation in
            item.seek(time: 7.85, discardPreroll: true) { continuation.resume(returning: $0) }
        }
        try #require(sought)
        try await eventually("final frame queued") { item.nextVideoPreviewFrame?.seconds == 7.9 }
        let finalFrame = try #require(item.nextVideoPreviewFrame?.corePixelBuffer)
        options.useMetal = true
        output.acquireMetalDrawable = gate.acquire
        player.play()
        output.readNextFrame()
        try await eventually("drawable acquisition pending") { gate.mainThreadAttempts.count == 1 }
        for _ in 0 ..< 10 {
            while item.getAudioOutputRender() != nil {}
            try await Task.sleep(for: .milliseconds(10))
        }
        try #require(player.playbackState == .playing)
        #expect(output.pixelBuffer !== finalFrame)

        gate.release.signal()
        try await eventually("final frame submitted before playback finishes") {
            if player.playbackState == .playing { output.readNextFrame() }
            return player.playbackState == .finished
        }
        #expect(output.pixelBuffer === finalFrame)
        gate.expectSerialOffMainRetries()
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil))
    func flushHidesThePreviousMetalImageWhenAnInFlightDrawableFails() async throws {
        let options = PreviewOutputOptions()
        options.useMetal = true
        let player = KSMEPlayer(url: fixture("long-gop-video-only.mp4"), options: options)
        let gate = DrawableGate()
        defer {
            gate.release.signal()
            player.shutdown()
        }
        player.prepareToPlay()
        let output = try #require(player.videoOutput as? MetalPlayView)
        try await eventually("initial Metal frame") {
            player.isReadyToPlay && player.loadState == .playable && output.pixelBuffer != nil
        }
        let retryFrame = VideoVTBFrame(fps: 24, isDovi: false)
        retryFrame.corePixelBuffer = try #require(output.pixelBuffer)
        let metalView = try #require(output.subviews.compactMap { $0 as? MetalView }.first)
        try #require(!metalView.isHidden)
        player.pause()
        output.acquireMetalDrawable = gate.acquire
        player.seek(time: 5.9) { _ in }
        try await eventually("in-flight Metal preview") { !gate.mainThreadAttempts.isEmpty }

        player.shutdown()
        #expect(output.pixelBuffer == nil)
        #expect(metalView.isHidden)
        gate.release.signal()
        try await eventually("failed in-flight drawable") { !metalView.acquiringDrawable }
        #expect(metalView.clearPending)
        output.presentPausedSeekFrame(retryFrame, isCurrent: { true }) { #expect(!$0) }
        try await eventually("failed clear drawable") { !metalView.acquiringDrawable }
        #expect(metalView.clearPending)
        try await eventually("clear with an available drawable") {
            guard metalView.clearPending else { return true }
            if !metalView.acquiringDrawable {
                output.presentPausedSeekFrame(retryFrame, isCurrent: { true }) { #expect(!$0) }
            }
            return false
        }
        gate.expectSerialOffMainRetries()
        #expect(metalView.isHidden)
        #expect(output.pixelBuffer == nil)
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil))
    func metalPlaybackAdvancesPastAnUndrawableFrame() async throws {
        let options = PreviewOutputOptions()
        options.useMetal = true
        options.rejectDarForWidth = 32
        let output = MetalPlayView(options: options)
        defer { output.invalidate() }
        let source = QueuedVideoSource()
        output.renderSource = source
        for width in [32, 64] {
            let frame = VideoVTBFrame(fps: 24, isDovi: false)
            var buffer: CVPixelBuffer?
            let attributes = [kCVPixelBufferIOSurfacePropertiesKey: [:]] as CFDictionary
            try #require(CVPixelBufferCreate(nil, width, 48, kCVPixelFormatType_32BGRA, attributes, &buffer) == noErr)
            frame.corePixelBuffer = try #require(buffer)
            source.frames.append(frame)
        }
        output.readNextFrame()
        #expect(output.pixelBuffer == nil)
        #expect(source.frames.count == 1)
        try await eventually("valid Metal frame after invalid geometry") {
            output.renderFrame()
            return output.pixelBuffer?.width == 64
        }
        #expect(source.frames.isEmpty)
    }

    @Test(arguments: [false, true])
    func invalidationDuringDisplayLayerReadinessDiscardsFrame(preview: Bool) throws {
        let output = MetalPlayView(options: PreviewOutputOptions())
        defer { output.invalidate() }
        let frame = VideoVTBFrame(fps: 24, isDovi: false)
        var buffer: CVPixelBuffer?
        try #require(CVPixelBufferCreate(nil, 64, 48, kCVPixelFormatType_32BGRA, nil, &buffer) == noErr)
        frame.corePixelBuffer = try #require(buffer)
        let source = QueuedVideoSource()
        output.renderSource = source
        var called = false
        output.isDisplayLayerReady = { [weak output] _, _ in
            guard let output else { return false }
            called = true
            let invalidated = DispatchSemaphore(value: 0)
            Thread.detachNewThread {
                output.invalidate()
                invalidated.signal()
            }
            #expect(invalidated.wait(timeout: .now() + 2) == .success)
            return true
        }
        if preview {
            var presented: Bool?
            output.presentPausedSeekFrame(frame, isCurrent: { true }) { presented = $0 }
            #expect(presented == false)
        } else {
            source.frames.append(frame)
            output.readNextFrame()
        }
        #expect(called)
        #expect(output.pixelBuffer == nil)
        #expect(source.clockUpdates.isEmpty)
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil), arguments: [false, true], [false, true])
    func invalidatingMetalRejectsAnInFlightDrawable(preview: Bool, pendingClear: Bool) async throws {
        let options = PreviewOutputOptions()
        options.useMetal = true
        let output = MetalPlayView(options: options)
        let source = QueuedVideoSource()
        output.renderSource = source
        let gate = DrawableGate(failedAttempts: 0)
        let drawableReady = DispatchSemaphore(value: 0)
        output.acquireMetalDrawable = { layer in
            let drawable = gate.acquire(layer)
            drawableReady.signal()
            _ = gate.release.wait(timeout: .now() + 5)
            return drawable
        }
        defer {
            gate.release.signal()
            output.invalidate()
        }
        let frame = VideoVTBFrame(fps: 24, isDovi: false)
        var buffer: CVPixelBuffer?
        let attributes = [kCVPixelBufferIOSurfacePropertiesKey: [:]] as CFDictionary
        try #require(CVPixelBufferCreate(nil, 64, 48, kCVPixelFormatType_32BGRA, attributes, &buffer) == noErr)
        frame.corePixelBuffer = try #require(buffer)
        var result: Bool?
        if preview {
            output.presentPausedSeekFrame(frame, isCurrent: { true }) { result = $0 }
        } else {
            source.frames.append(frame)
            output.readNextFrame()
        }
        try await eventually("drawable acquisition") { drawableReady.wait(timeout: .now()) == .success }
        let metalView = try #require(output.subviews.compactMap { $0 as? MetalView }.first)
        if pendingClear {
            output.flush()
            try #require(metalView.clearPending)
        }
        output.invalidate()
        #expect(!metalView.clearPending)
        #expect(!output.hasPendingPlaybackFrame)
        gate.release.signal()
        try await eventually("invalidated drawable completion") { !metalView.acquiringDrawable }
        if preview { #expect(result == false) }
        #expect(output.pixelBuffer == nil)
        #expect(source.clockUpdates.isEmpty)
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil))
    func offMainPlayerDeinitCancelsAnInFlightMetalDrawable() async throws {
        let options = PreviewOutputOptions()
        options.useMetal = true
        let player = OSAllocatedUnfairLock(uncheckedState: Optional(KSMEPlayer(url: fixture("silent.mp4"), options: options)))
        let output = try #require(player.withLockUnchecked { $0?.videoOutput as? MetalPlayView })
        let drawableReady = DispatchSemaphore(value: 0)
        let releaseDrawable = DispatchSemaphore(value: 0)
        let drawableAttempts = OSAllocatedUnfairLock(initialState: 0)
        output.acquireMetalDrawable = { layer in
            let attempt = drawableAttempts.withLock { count in
                count += 1
                return count
            }
            // Force one transient miss before attempting a real drawable.
            guard attempt > 1, let drawable = layer.nextDrawable() else { return nil }
            drawableReady.signal()
            _ = releaseDrawable.wait(timeout: .now() + 10)
            return drawable
        }
        defer { releaseDrawable.signal() }

        let frame = VideoVTBFrame(fps: 24, isDovi: false)
        var buffer: CVPixelBuffer?
        let attributes = [kCVPixelBufferIOSurfacePropertiesKey: [:]] as CFDictionary
        try #require(CVPixelBufferCreate(nil, 64, 48, kCVPixelFormatType_32BGRA, attributes, &buffer) == noErr)
        frame.corePixelBuffer = try #require(buffer)
        var result: Bool?
        output.presentPausedSeekFrame(frame, isCurrent: { true }) { result = $0 }
        try await eventually("drawable acquisition after a transient miss") {
            if drawableReady.wait(timeout: .now()) == .success { return true }
            if result == false {
                result = nil
                output.presentPausedSeekFrame(frame, isCurrent: { true }) { result = $0 }
            }
            return false
        }
        #expect(drawableAttempts.withLock { $0 } >= 2)
        let metalView = try #require(output.subviews.compactMap { $0 as? MetalView }.first)
        output.flush()
        try #require(metalView.clearPending)

        let deallocated = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            player.withLockUnchecked { $0 = nil }
            deallocated.signal()
        }
        let waitForDeinit = { deallocated.wait(timeout: .now() + 5) == .success }
        try #require(waitForDeinit())
        #expect(metalView.clearPending, "The worker must leave view cleanup to the main actor")
        var lateResult: Bool?
        output.presentPausedSeekFrame(frame, isCurrent: { true }) { lateResult = $0 }
        #expect(lateResult == false, "Cancellation must take effect before main runs cleanup")

        releaseDrawable.signal()
        try await eventually("cancelled drawable and clear") { !metalView.acquiringDrawable && !metalView.clearPending }
        #expect(result == false)
        #expect(output.pixelBuffer == nil)
    }

    @Test(.enabled(if: MTLCreateSystemDefaultDevice() != nil))
    func squarePixelMetalDrawableUsesSourceHeight() async throws {
        let options = PreviewOutputOptions()
        options.useMetal = true
        let output = MetalPlayView(options: options)
        defer { output.invalidate() }
        let frame = VideoVTBFrame(fps: 24, isDovi: false)
        var buffer: CVPixelBuffer?
        try #require(CVPixelBufferCreate(nil, 1920, 1080, kCVPixelFormatType_32BGRA, nil, &buffer) == noErr)
        let pixelBuffer: CVPixelBuffer = try #require(buffer)
        frame.corePixelBuffer = pixelBuffer
        output.acquireMetalDrawable = { _ in nil }
        output.presentPausedSeekFrame(frame, isCurrent: { true }, completion: { _ in })
        let view = try #require(output.subviews.compactMap { $0 as? MetalView }.first)
        let layer = try #require(view.metalLayer)
        #expect(layer.drawableSize == CGSize(width: 1920, height: 1080))
    }

    @Test(arguments: [0.5, 1.0, 2.0])
    func videoOnlyClockKeepsRateAcrossRenderTicksAndPause(rate: Double) throws {
        var clock = VideoPlaybackClock()
        clock.setRate(rate, at: 1)
        clock.setRunning(true, at: 1)
        clock.noteFrame(10, at: 1)
        clock.noteFrame(10.1, at: 1.125)
        #expect(try #require(clock.time(at: 2)) == 10 + rate)
        clock.setRunning(false, at: 2)
        #expect(clock.time(at: 10) == 10 + rate)
        clock.setRunning(true, at: 10)
        #expect(clock.time(at: 11) == 10 + rate * 2)
        clock.setRate(1.0, at: 11)
        #expect(clock.time(at: 12) == 11 + rate * 2)
    }

    @Test(arguments: [false, true])
    func videoOnlyPacingReanchorsAcrossPTSDiscontinuity(backwards: Bool) {
        let options = KSOptions()
        let item = MEPlayerItem(url: fixture("silent.mp4"), options: options)
        defer { item.shutdown() }
        let track = SyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: 4, options: options)
        let start: Double = backwards ? 3_600 : 0
        let next: Int64 = backwards ? 0 : 30
        item.setVideo(time: CMTime(seconds: start), position: 0)

        let first = VideoVTBFrame(fps: 2, isDovi: false)
        first.timebase = Timebase(num: 1, den: 2)
        first.timestamp = next * 2
        let later = VideoVTBFrame(fps: 2, isDovi: false)
        later.timebase = first.timebase
        later.timestamp = first.timestamp + 1
        track.outputRenderQueue.push(first)
        track.outputRenderQueue.push(later)

        #expect(item.pacedVideoFrame(from: track) === first)
        #expect(item.pacedVideoFrame(from: track) == nil)
        #expect(track.outputRenderQueue.peek() === later)
    }

    @Test func silentVideoIgnoresAudioDelayAndReportsSoftwareDecode() async throws {
        let options = KSOptions()
        options.videoDelay = -60
        options.hardwareDecode = true
        options.asynchronousDecompression = false
        let item = MEPlayerItem(url: fixture("silent.mp4"), options: options)
        defer { item.shutdown() }
        let probe = SourceProbe()
        item.delegate = probe
        item.setVideoPlaybackRate(2)
        item.prepareToPlay()
        try await eventually { probe.isOpen }
        item.setVideoPlaybackRunning(true)
        var frames: [VideoVTBFrame] = []
        try await eventually {
            if let frame = item.getVideoOutputRender(force: false) {
                frames.append(frame)
                item.setVideo(time: frame.cmtime, position: frame.position)
            }
            return frames.count >= 3
        }
        #expect(frames[2].seconds > frames[0].seconds)
        #expect(item.dynamicInfo.audioVideoSyncDiff == 0)
        #expect(!item.isHardwareDecoding)
        #expect(options.hardwareDecode)
    }

    @Test func mjpegOutlastsShortAudio() async throws {
        let options = KSOptions()
        options.hardwareDecode = false
        let item = MEPlayerItem(url: fixture("variants.mp4"), options: options)
        defer { item.shutdown() }
        let probe = SourceProbe()
        item.delegate = probe
        item.prepareToPlay()
        try await eventually { probe.isOpen }
        var videoTime = 0.0
        // Let the audio queue drain without consuming the rest of the video.
        var audioFrames = 0
        try await eventually {
            while item.getAudioOutputRender() != nil { audioFrames += 1 }
            return audioFrames >= 6
        }
        // Give the audio render callback another pass at EOF.
        for _ in 0 ..< 5 {
            _ = item.getAudioOutputRender()
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(!probe.isFinished)
        try await eventually {
            while let frame = item.getVideoOutputRender(force: true) {
                videoTime = frame.seconds
            }
            _ = item.getAudioOutputRender()
            return probe.isFinished
        }
        #expect(videoTime >= 2.8)
    }

    private func makeWave34HLSFixture(in directory: URL) throws -> URL {
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        try FileManager.default.copyItem(at: fixture("muxed.ts"), to: directory.appendingPathComponent("muxed.ts"))
        let playlist = """
        #EXTM3U
        #EXT-X-TARGETDURATION:1
        #EXTINF:1,
        muxed.ts
        #EXT-X-ENDLIST
        """
        for name in ["low", "high"] {
            try playlist.write(to: directory.appendingPathComponent("\(name).m3u8"), atomically: true, encoding: .utf8)
        }
        let master = directory.appendingPathComponent("master.m3u8")
        try """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=100000
        low.m3u8
        #EXT-X-STREAM-INF:BANDWIDTH=250000
        high.m3u8
        """.write(to: master, atomically: true, encoding: .utf8)
        return master
    }

    @Test func manualAudioSurvivesABRVideoSwitch() async throws {
        let options = AdaptationOptions()
        options.hardwareDecode = false
        options.videoAdaptable = true
        options.syncDecodeVideo = true
        options.maxBufferDuration = 0
        options.preferredForwardBufferDuration = 0
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let item = MEPlayerItem(url: try makeWave34HLSFixture(in: directory), options: options)
        defer { item.shutdown() }
        let probe = SourceProbe(holdOpen: true)
        defer { probe.releaseOpen() }
        item.delegate = probe
        item.prepareToPlay()
        try await eventually { probe.isOpen }
        // Hold demux before EOF while avoiding a seek queued behind sourceDidOpened.
        options.isLiveStream = true
        let audio = item.assetTracks.filter { $0.mediaType == .audio }
        let manual = try #require(audio.first(where: { !$0.isEnabled }))
        #expect(item.select(track: manual))
        let initialVideo = try #require(item.assetTracks.first { $0.mediaType == .video && $0.isEnabled })
        options.shouldAdapt = true
        try await eventually {
            item.codecDidChangeCapacity()
            return probe.bitrateChanges == 1
        }
        #expect(!initialVideo.isEnabled)
        #expect(audio.filter(\.isEnabled).map(\.trackID) == [manual.trackID])
    }

    @Test func failedDemuxSeekLeavesTheMediaClockAtItsPreviousPosition() async throws {
        let options = KSOptions()
        // The MOV demuxer rejects raw byte seeks (AVFMT_NO_BYTE_SEEK).
        options.seekFlags = AVSEEK_FLAG_BYTE
        options.hardwareDecode = false
        let item = MEPlayerItem(url: fixture("silent.mp4"), options: options)
        defer { item.shutdown() }
        let probe = SourceProbe()
        item.delegate = probe
        item.prepareToPlay()
        try await eventually { probe.isOpen }
        item.setVideo(time: CMTime(seconds: 0.75), position: 100)
        let before = item.currentPlaybackTime
        #expect(before == 0.75)
        let result = await withCheckedContinuation { continuation in
            item.seek(time: 300) { continuation.resume(returning: $0) }
        }
        #expect(!result)
        #expect(item.currentPlaybackTime == before)
    }

    @Test func clockReanchorStartsANewExtrapolationWindowWithoutMovingMediaTime() {
        var clock = KSClock()
        let media = CMTime(seconds: 42, preferredTimescale: 600)
        clock.time = media
        // Model a resume notification that arrives after the pause: the clock
        // must extrapolate from the resume instant instead of adding the whole
        // pause to the last reported media time.
        clock.reanchor(at: clock.lastMediaTime - 5)
        let resumed = clock.getTime()
        #expect(abs(resumed - 47) < 0.5)
        #expect(clock.time == media)
        #expect(clock.position == 0)

        // A reanchor without a pause keeps the current media position.
        clock.reanchor()
        #expect(clock.getTime() >= 42)
        #expect(clock.getTime() < 43)
    }

    @Test func avPlayerReportedDurationAndSizeStayFiniteForLiveStreams() {
        #expect(KSAVPlayer.finiteDuration(.nan) == 0)
        #expect(KSAVPlayer.finiteDuration(.infinity) == 0)
        #expect(KSAVPlayer.finiteDuration(-1) == 0)
        #expect(KSAVPlayer.finiteDuration(0) == 0)
        #expect(KSAVPlayer.finiteDuration(12.5) == 12.5)
        #expect(KSAVPlayer.estimatedFileSize(bitRate: .nan, duration: 10) == 0)
        #expect(KSAVPlayer.estimatedFileSize(bitRate: 0, duration: 10) == 0)
        #expect(KSAVPlayer.estimatedFileSize(bitRate: 800_000, duration: .infinity) == 0)
        #expect(KSAVPlayer.estimatedFileSize(bitRate: -1, duration: 10) == 0)
        #expect(KSAVPlayer.estimatedFileSize(bitRate: 800_000, duration: 10) == 1_000_000)
    }

    @Test func avPlayerRejectsNonFiniteSeeksWithoutPerformingThem() throws {
        let engine = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { engine.shutdown() }
        var performed = 0
        for invalid: TimeInterval in [.nan, .infinity, -.infinity] {
            var result: Bool?
            engine.seek(time: invalid, performSeek: { _, _ in performed += 1 }, completion: { result = $0 })
            // The caller owns the completion and must not hang when AVPlayer
            // would otherwise be handed an invalid CMTime.
            #expect(result == false)
        }
        #expect(performed == 0)
    }

    @Test func audioRendererIgnoresInvalidPlaybackRates() {
        let renderer = AudioRendererPlayer()
        #expect(renderer.playbackRate == 1)
        for invalid: Float in [.nan, .infinity, -.infinity, 0, -2] {
            renderer.playbackRate = invalid
            #expect(renderer.playbackRate == 1)
        }
        renderer.playbackRate = 1.5
        #expect(renderer.playbackRate == 1.5)
    }

    @Test func mePlayerIgnoresInvalidPlaybackRates() throws {
        let player = KSMEPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { player.shutdown() }
        player.playbackRate = 2
        for invalid: Float in [.nan, .infinity, -.infinity, 0, -1] {
            player.playbackRate = invalid
            #expect(player.playbackRate == 2)
        }
    }

    @Test func metalPlayViewContentModeMirrorsDisplayLayerGravity() {
        let output = MetalPlayView(options: PreviewOutputOptions())
        defer { output.invalidate() }
        output.contentMode = .scaleAspectFit
        #expect(output.contentMode == .scaleAspectFit)
        #expect(output.displayLayer.videoGravity == .resizeAspect)
        let expectations: [(UIViewContentMode, AVLayerVideoGravity)] = [
            (.scaleToFill, .resize),
            (.scaleAspectFit, .resizeAspect),
            (.scaleAspectFill, .resizeAspectFill),
        ]
        for (mode, gravity) in expectations {
            output.contentMode = mode
            #expect(output.contentMode == mode)
            #expect(output.displayLayer.videoGravity == gravity)
        }
    }
}

private final class LiveSelectionOptions: KSOptions {
    private(set) var capacities: [CapacityProtocol] = []

    override func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive _: Bool) -> UInt8 { 4 }

    override func playable(capacitys: [CapacityProtocol], isFirst: Bool, isSeek: Bool) -> LoadingState {
        capacities = capacitys
        return super.playable(capacitys: capacitys, isFirst: isFirst, isSeek: isSeek)
    }
}

private final class EnginePlaybackProbe: MediaPlayerDelegate {
    var completions = 0
    func readyToPlay(player _: some MediaPlayerProtocol) {}
    func changeLoadState(player _: some MediaPlayerProtocol) {}
    func changeBuffering(player _: some MediaPlayerProtocol, progress _: Int) {}
    func playBack(player _: some MediaPlayerProtocol, loopCount _: Int) {}
    func finish(player _: some MediaPlayerProtocol, error _: Error?) { completions += 1 }
}

private final class RendererSource: OutputRenderSourceDelegate {
    private let lock = NSLock()
    private var frames = [AudioFrame]()
    private var times = [CMTime]()
    private var requests = 0

    func provide(_ frames: [AudioFrame]) { lock.withLock { self.frames.append(contentsOf: frames) } }
    func discardFrames() { lock.withLock { frames.removeAll() } }

    func takeReportedTimes() -> [CMTime] {
        lock.withLock {
            let reported = times
            times.removeAll()
            return reported
        }
    }

    var requestCount: Int { lock.withLock { requests } }

    func getAudioOutputRender() -> AudioFrame? {
        lock.withLock {
            requests += 1
            return frames.isEmpty ? nil : frames.removeFirst()
        }
    }

    func setAudio(time: CMTime, position _: Int64) { lock.withLock { times.append(time) } }
    func getVideoOutputRender(force _: Bool) -> VideoVTBFrame? { nil }
    func setVideo(time _: CMTime, position _: Int64) {}
}

private func rendererFrame(at timestamp: Int64, samples: UInt32, format: AVAudioFormat) -> AudioFrame {
    let size = Int(samples) * Int(format.streamDescription.pointee.mBytesPerFrame)
    let frame = AudioFrame(dataSize: size, audioFormat: format)
    frame.data.first??.initialize(repeating: 0, count: size)
    frame.timebase = Timebase(num: 1, den: 1_000)
    frame.timestamp = timestamp
    frame.duration = Int64(Double(samples) * 1_000 / format.sampleRate)
    frame.numberOfSamples = samples
    return frame
}

@MainActor
@Suite(.mediaFixture)
struct Wave10PlaybackRegressionTests {
    @Test func rendererResumesAfterLiveAudioTrackFlush() async throws {
        let renderer = AudioRendererPlayer()
        let source = RendererSource()
        renderer.renderSource = source
        defer { renderer.pause() }
        let firstFormat = try #require(AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: 16_000,
                                                    channels: 1, interleaved: true))
        let secondFormat = try #require(AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: 48_000,
                                                     channels: 1, interleaved: true))
        source.provide([rendererFrame(at: 3_000, samples: 800, format: firstFormat)])
        renderer.play()
        try await eventually { source.takeReportedTimes().contains { $0.seconds == 3 } }
        try await eventually { renderer.renderer.status == .rendering }

        source.discardFrames()
        let requestsBeforeFlush = source.requestCount
        renderer.flush()
        try await eventually { source.requestCount > requestsBeforeFlush }
        // Model an already-ready renderer that never sends another readiness notification.
        renderer.renderer.stopRequestingMediaData()
        try await Task.sleep(for: .milliseconds(45))
        _ = source.takeReportedTimes()
        source.provide([rendererFrame(at: 9_000, samples: 4_800, format: secondFormat)])

        // The new anchor is reported on enqueue. A later timestamp proves the clock is running again.
        var resumedTimes = [CMTime]()
        try await eventually {
            resumedTimes.append(contentsOf: source.takeReportedTimes())
            return resumedTimes.contains { $0.seconds > 9 } && renderer.renderer.status == .rendering
        }
        #expect(resumedTimes.first?.seconds == 9)
    }
}

@MainActor
@Suite(.mediaFixture)
struct Wave7PlaybackRegressionTests {
    @Test func noPlayableTracksReportAnErrorAndAllowFallback() async throws {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + ".srt")
        try Data("1\n00:00:00,000 --> 00:00:02,000\nCaption only\n\n".utf8).write(to: url)
        defer { try? FileManager.default.removeItem(at: url) }
        let sourceProbe = SourceProbe()
        let item = MEPlayerItem(url: url, options: KSOptions())
        defer { item.shutdown() }
        item.delegate = sourceProbe
        item.prepareToPlay()
        try await eventually { sourceProbe.error != nil }
        #expect(sourceProbe.error?.domain == KSPlayerErrorDomain)
        #expect(sourceProbe.error?.code == KSPlayerErrorCode.videoTracksUnplayable.rawValue)
        #expect(!sourceProbe.isFinished)

        let options = KSOptions()
        options.registerRemoteControll = false
        options.firstPlayerTypeOverride = KSMEPlayer.self
        options.secondPlayerTypeOverride = KSAVPlayer.self
        let layer = KSPlayerLayer(url: url, isAutoPlay: true, options: options)
        defer { layer.stop() }
        try await eventually { layer.player is KSAVPlayer }
    }

    @Test(arguments: [false, true])
    func liveAudioSelectionPreservesVideoQueue(seekableLiveInput: Bool) async throws {
        var url = fixture("variants.mp4")
        var server: PlaybackHTTPFixture?
        if !seekableLiveInput {
            let content = try Data(contentsOf: url)
            let fixtureServer = try PlaybackHTTPFixture { _ in
                .init(status: 200, type: "video/mp4", body: content)
            }
            server = fixtureServer
            url = try await fixtureServer.url("/variants.mp4")
        }
        defer { server?.stop() }
        let options = LiveSelectionOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = true
        options.syncDecodeAudio = false
        options.seekFlags = AVSEEK_FLAG_BYTE | AVSEEK_FLAG_BACKWARD
        let item = MEPlayerItem(url: url, options: options)
        let probe = SourceProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()
        try await eventually { probe.isOpen }
        try #require(item.seekable == seekableLiveInput)
        let alternate = try #require(item.assetTracks.first { $0.mediaType == .audio && !$0.isEnabled })
        try await eventually {
            options.capacities.first { $0.mediaType == .video }?.frameCount == 4
        }
        let video = try #require(options.capacities.first { $0.mediaType == .video } as? SyncPlayerItemTrack<VideoVTBFrame>)
        let bufferedFrame = try #require(video.outputRenderQueue.peek())
        options.isLiveStream = seekableLiveInput
        #expect(item.select(track: alternate))
        #expect(alternate.isEnabled)
        #expect(video.outputRenderQueue.peek() === bufferedFrame)
        try await Task.sleep(for: .milliseconds(50))
        #expect(options.seekFlags & AVSEEK_FLAG_BACKWARD != 0)
        #expect(!probe.isFinished)
    }

    @Test func queuedCallbacksFromReplacedItemAreIgnored() async throws {
        let options = KSOptions()
        options.videoDisable = true
        let player = KSMEPlayer(url: fixture("variants.mp4"), options: options)
        defer { player.shutdown() }
        let oldItem = try #require(player.audioOutput.renderSource as? MEPlayerItem)
        let probe = EnginePlaybackProbe()
        player.delegate = probe
        // Hold the main actor until the old callbacks have been queued.
        func postOldCallbacks() -> DispatchTimeoutResult {
            let posted = DispatchSemaphore(value: 0)
            Thread.detachNewThread {
                player.sourceDidFailed(oldItem, error: NSError(errorCode: .videoTracksUnplayable))
                player.sourceDidFinished(oldItem)
                player.sourceDidChange(oldItem, loadingState: .init(loadedTime: 1, progress: 100, packetCount: 1,
                                                                  frameCount: 1, isEndOfFile: false, isPlayable: true,
                                                                  isFirst: false, isSeek: false, isStarved: false))
                posted.signal()
            }
            return posted.wait(timeout: .now() + 15)
        }
        try #require(postOldCallbacks() == .success)
        player.replace(url: fixture("ungrouped-audio.mp4"), options: options)
        player.play()
        try await Task.sleep(for: .milliseconds(50))
        #expect(player.playbackState == .playing)
        #expect(player.loadState == .idle)
        #expect(probe.completions == 0)

        let newItem = try #require(player.audioOutput.renderSource as? MEPlayerItem)
        player.sourceDidFinished(newItem)
        #expect(player.playbackState == .finished)
        #expect(probe.completions == 1)
    }

    @Test func fullyBufferedShortVODStartsWithLongBufferTarget() async throws {
        let options = KSOptions()
        options.preferredForwardBufferDuration = 30
        let player = KSAVPlayer(url: fixture("silent.mp4"), options: options)
        defer { player.shutdown() }
        player.prepareToPlay()
        player.play()
        try await eventually("short VOD's full buffer and advancing clock") {
            player.isReadyToPlay && player.loadState == .playable && player.bufferingProgress == 100 && player.currentPlaybackTime > 0
        }
        #expect(player.duration < options.preferredForwardBufferDuration)
    }

    @Test(arguments: [0, 1, 30])
    func shortVODBufferIsRecognizedAtEOFBeforeReadiness(unbufferedTicks: Int64) {
        let player = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { player.shutdown() }
        let item = ShortVODEndItem(unbufferedTicks: unbufferedTicks)
        item.preferredForwardBufferDuration = 30
        #expect(!player.isReadyToPlay)

        player.updatePlayableDuration(item: item)

        let fullyBuffered = unbufferedTicks <= 1
        #expect(player.bufferingProgress == (fullyBuffered ? 100 : 0))
        #expect(player.loadState == (fullyBuffered ? .playable : .idle))
        #expect(player.playableTime == (fullyBuffered ? 3 : 0))
    }

    @Test func engineShutdownUninstallsAudioCallbacksAndReplaceRestoresThem() async throws {
        let options = KSOptions()
        options.videoDisable = true
        let player = KSMEPlayer(url: fixture("variants.mp4"), options: options)
        defer { player.shutdown() }
        let audio = try #require(player.audioOutput as? AudioEnginePlayer)
        player.prepareToPlay()
        try await eventually { player.isReadyToPlay }
        #expect(audio.outputCallbacksInstalled.configurationChange)
        #expect(audio.outputCallbacksInstalled.renderNotify)

        player.pause()
        NotificationCenter.default.post(name: .AVAudioEngineConfigurationChange, object: audio.engine)
        player.shutdown()
        await Task.yield()
        #expect(!audio.outputCallbacksInstalled.configurationChange)
        #expect(!audio.outputCallbacksInstalled.renderNotify)
        #expect(audio.renderSource == nil)
        #expect(!audio.engine.isRunning)

        player.replace(url: fixture("ungrouped-audio.mp4"), options: options)
        #expect(player.audioOutput === audio)
        player.prepareToPlay()
        try await eventually { player.isReadyToPlay }
        #expect(audio.outputCallbacksInstalled.configurationChange)
        #expect(audio.outputCallbacksInstalled.renderNotify)
    }

    @Test func rendererEnqueuesFirstFrameAndReanchorsAfterEmptyLoopRestart() async throws {
        let renderer = AudioRendererPlayer()
        let source = RendererSource()
        renderer.renderSource = source
        defer { renderer.pause() }
        let firstFormat = try #require(AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: 16_000,
                                                    channels: 1, interleaved: true))
        let secondFormat = try #require(AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: 48_000,
                                                     channels: 1, interleaved: true))

        source.provide([rendererFrame(at: 3_000, samples: 800, format: firstFormat)])
        renderer.play()
        var firstTime: CMTime?
        try await eventually {
            firstTime = source.takeReportedTimes().first
            return firstTime != nil
        }
        try await eventually { renderer.renderer.status == .rendering }
        #expect(firstTime?.seconds == 3)

        renderer.flush()
        renderer.play()
        _ = source.takeReportedTimes()
        let requests = source.requestCount
        try await eventually { source.requestCount > requests }
        #expect(source.takeReportedTimes().isEmpty)

        source.provide([
            rendererFrame(at: 9_000, samples: 100, format: firstFormat),
            rendererFrame(at: 9_006, samples: 0, format: firstFormat),
            rendererFrame(at: 9_007, samples: 2_400, format: secondFormat),
        ])
        var resumedTime: CMTime?
        try await eventually {
            resumedTime = source.takeReportedTimes().first
            return resumedTime != nil
        }
        #expect(resumedTime?.seconds == 9)
        #expect(renderer.renderer.status == .rendering)
    }

    @Test func avPlayerSeekSettlesImmediatelyOnSupersessionInvalidationAndDeinit() async throws {
        var heldCallbacks = [@Sendable (Bool) -> Void]()
        var player: KSAVPlayer? = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        var results1 = [Bool]()
        var results2 = [Bool]()

        player?.seek(time: 1.0, performSeek: { _, cb in heldCallbacks.append(cb) }) {
            results1.append($0)
        }
        #expect(results1.isEmpty)
        #expect(player?.playbackState == .seeking)

        // Superseding seek must settle the previous completion immediately without
        // waiting for the held backend callback.
        player?.seek(time: 2.0, performSeek: { _, cb in heldCallbacks.append(cb) }) {
            results2.append($0)
        }
        #expect(results1 == [false])
        #expect(results2.isEmpty)
        #expect(heldCallbacks.count == 2)

        // Late backend callback for the superseded seek must be ignored.
        heldCallbacks[0](true)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(results1 == [false])
        #expect(results2.isEmpty)
        #expect(player?.playbackState == .seeking)

        // Releasing the player while seek 2 is still held must settle it immediately.
        player = nil
        #expect(results2 == [false])
        heldCallbacks[1](true)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(results2 == [false])

        // Invalidation via shutdown() must also settle an in-flight seek immediately.
        let secondPlayer = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        var heldShutdownCallback: (@Sendable (Bool) -> Void)?
        var results3 = [Bool]()
        secondPlayer.seek(time: 1.0, performSeek: { _, cb in heldShutdownCallback = cb }) {
            results3.append($0)
        }
        #expect(results3.isEmpty)
        secondPlayer.shutdown()
        #expect(results3 == [false])
        heldShutdownCallback?(true)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(results3 == [false])
    }

    @Test func mePlayerWithAudioUnitNormalizesPlaybackRateToAtempoBounds() {
        let options = KSOptions()
        options.videoDisable = true
        let audioUnit = AudioUnitPlayer(findOutputComponent: { _ in nil })
        let player = KSMEPlayer(url: fixture("silent.mp4"), options: options, audioOutput: audioUnit)
        defer { player.shutdown() }

        player.playbackRate = 0.25
        #expect(player.playbackRate == 0.5)
        #expect(audioUnit.playbackRate == 0.5)
        #expect(options.audioFilters == ["atempo=0.5"])

        player.playbackRate = 120
        #expect(player.playbackRate == 100)
        #expect(audioUnit.playbackRate == 100)
        #expect(options.audioFilters == ["atempo=100.0"])

        player.playbackRate = 1.0
        #expect(player.playbackRate == 1.0)
        #expect(audioUnit.playbackRate == 1.0)
        #expect(options.audioFilters.isEmpty)
    }

    @Test func audioInterruptionEndedNeverAutoplaysReplacementItem() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.firstPlayerTypeOverride = KSAVPlayer.self
        options.disableFallbackPlayer = true
        let urlA = fixture("silent.mp4")
        let urlB = fixture("variants.mp4")
        let layer = KSPlayerLayer(url: urlA, isAutoPlay: false, options: options)
        defer { layer.stop() }

        // Start item A, pause it via audio interruption, then replace with item B.
        layer.play()
        try await eventually("item A playing") { layer.player.isReadyToPlay && layer.state.isPlaying }
        layer.handleAudioInterruptionBegan()
        #expect(layer.state == .paused)

        layer.set(url: urlB, options: options)
        #expect(layer.url == urlB)

        // Interruption ending for item A must never start replacement item B.
        layer.handleAudioInterruptionEnded(shouldResume: true)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        try await Task.sleep(for: .milliseconds(50))
        #expect(!layer.state.isPlaying)
        #expect(layer.url == urlB)

        // Same-item interruption still resumes when nothing intervened.
        layer.play()
        try await eventually("item B playing") { layer.player.isReadyToPlay && layer.state.isPlaying }
        layer.handleAudioInterruptionBegan()
        #expect(layer.state == .paused)
        layer.handleAudioInterruptionEnded(shouldResume: true)
        try await eventually("item B resumed after interruption") { layer.state.isPlaying }

        // An explicit user pause during the interruption suppresses auto-resume.
        layer.handleAudioInterruptionBegan()
        #expect(layer.state == .paused)
        layer.pause()
        layer.handleAudioInterruptionEnded(shouldResume: true)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        try await Task.sleep(for: .milliseconds(50))
        #expect(layer.state == .paused)
        #expect(!layer.state.isPlaying)
    }

    @Test func failedPiPStartDoesNotDismissUIOrResumePlayback() async throws {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.disableFallbackPlayer = true
        let layer = KSPlayerLayer(url: fixture("silent.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let engine = MockPiPAVPlayer(url: layer.url, options: options)
        let window = NSWindow(contentRect: .zero, styleMask: [.titled, .miniaturizable], backing: .buffered, defer: true)
        window.isReleasedWhenClosed = false
        window.contentView = engine.view
        defer { window.close() }
        layer.player = engine
        layer.pause()
        engine.isMuted = true

        let controller = engine.mockController
        controller.popsViewControllerForTesting = true
        var dismissCount = 0
        var restoreCount = 0
        controller.onDismissUserInterfaceForTesting = { dismissCount += 1 }
        controller.onRestoreUserInterfaceForTesting = { restoreCount += 1 }

        // Request PiP; UI dismissal must wait until AVKit confirms active start.
        layer.isPipActive = true
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(dismissCount == 0)
        #expect(!controller.didDismissUserInterface)

        // When PiP fails to start, the UI was never dismissed and playback stays paused/muted.
        layer.pictureInPictureController(
            controller,
            failedToStartPictureInPictureWithError: NSError(domain: "PiPTest", code: 1)
        )
        #expect(!layer.isPipActive)
        #expect(dismissCount == 0)
        #expect(restoreCount == 0)
        #expect(layer.state == .paused)
        #expect(engine.isMuted)

        // Once AVKit confirms active start, dismissal runs and restore brings UI & playback back.
        layer.isPipActive = true
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        controller.mockActive = true
        layer.pictureInPictureControllerDidStartPictureInPicture(controller)
        #expect(dismissCount == 1)
        #expect(controller.didDismissUserInterface)

        var restored = false
        layer.pictureInPictureController(controller, restoreUserInterfaceForPictureInPictureStopWithCompletionHandler: { restored = $0 })
        #expect(restored)
        #expect(restoreCount == 1)
        #expect(!layer.isPipActive)
        #expect(!engine.isMuted)
        #expect(layer.state != .paused)
    }

    @Test func stoppingOrReplacingDuringActivePiPDoesNotRestoreUIOrResumePlayback() async throws {
        // Case A: stop() during active PiP with isPipPopViewController enabled.
        let options = KSOptions()
        options.registerRemoteControll = false
        options.disableFallbackPlayer = true
        let layer = KSPlayerLayer(url: fixture("silent.mp4"), isAutoPlay: false, options: options)
        defer { layer.stop() }
        let engine = MockPiPAVPlayer(url: layer.url, options: options)
        layer.player = engine
        layer.pause()
        engine.isMuted = true

        let controller = engine.mockController
        controller.popsViewControllerForTesting = true
        var restoreCount = 0
        controller.onRestoreUserInterfaceForTesting = { restoreCount += 1 }

        layer.isPipActive = true
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        controller.mockActive = true
        layer.pictureInPictureControllerDidStartPictureInPicture(controller)
        #expect(controller.didDismissUserInterface)
        #expect(layer.isPipActive)

        layer.stop()
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        try await Task.sleep(for: .milliseconds(50))
        #expect(!layer.isPipActive)
        #expect(!controller.isPictureInPictureActive)
        #expect(!controller.didDismissUserInterface)
        #expect(restoreCount == 0)
        #expect(layer.state == .initialized)
        #expect(engine.isMuted)

        // Case B: replacing URL during active PiP with isAutoPlay == false.
        let replaceOptions = KSOptions()
        replaceOptions.registerRemoteControll = false
        replaceOptions.firstPlayerTypeOverride = KSAVPlayer.self
        replaceOptions.disableFallbackPlayer = true
        let replaceLayer = KSPlayerLayer(url: fixture("silent.mp4"), isAutoPlay: false, options: replaceOptions)
        defer { replaceLayer.stop() }
        let replaceEngine = MockPiPAVPlayer(url: replaceLayer.url, options: replaceOptions)
        replaceLayer.player = replaceEngine
        replaceLayer.pause()
        replaceEngine.isMuted = true

        let replaceController = replaceEngine.mockController
        replaceController.popsViewControllerForTesting = true
        var replaceRestoreCount = 0
        replaceController.onRestoreUserInterfaceForTesting = { replaceRestoreCount += 1 }

        replaceLayer.isPipActive = true
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        replaceController.mockActive = true
        replaceLayer.pictureInPictureControllerDidStartPictureInPicture(replaceController)
        #expect(replaceLayer.isPipActive)

        replaceLayer.set(url: fixture("variants.mp4"), options: replaceOptions)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        try await Task.sleep(for: .milliseconds(50))
        #expect(!replaceLayer.isPipActive)
        #expect(!replaceController.isPictureInPictureActive)
        #expect(replaceRestoreCount == 0)
        #expect(!replaceLayer.state.isPlaying)
        #expect(replaceEngine.isMuted)

        // Case C: swapping layer.player directly stops old controller without restoring or touching new controller.
        let swapEngine1 = MockPiPAVPlayer(url: fixture("silent.mp4"), options: replaceOptions)
        let swapEngine2 = MockPiPAVPlayer(url: fixture("variants.mp4"), options: replaceOptions)
        let swapLayer = KSPlayerLayer(url: fixture("silent.mp4"), isAutoPlay: false, options: replaceOptions)
        defer { swapLayer.stop() }
        swapLayer.player = swapEngine1
        swapEngine1.isMuted = true
        swapEngine1.mockController.popsViewControllerForTesting = true
        var swapRestoreCount = 0
        swapEngine1.mockController.onRestoreUserInterfaceForTesting = { swapRestoreCount += 1 }

        swapLayer.isPipActive = true
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        swapEngine1.mockController.mockActive = true
        swapLayer.pictureInPictureControllerDidStartPictureInPicture(swapEngine1.mockController)
        #expect(swapLayer.isPipActive)

        swapLayer.player = swapEngine2
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(!swapLayer.isPipActive)
        #expect(!swapEngine1.mockController.isPictureInPictureActive)
        #expect(swapRestoreCount == 0)
        #expect(swapEngine2.mockController.stopPictureInPictureCallCount == 0)
        #expect(!swapLayer.state.isPlaying)
    }

    @Test func avPlayerReentrantSeekInCancelledCallbackNeverSavesSeekingOrSurvivesTeardown() async throws {
        // 1. Shutdown: reentrant seek in cancelled callback is rejected and state stays .stopped.
        let shutdownPlayer = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        var heldShutdown1: (@Sendable (Bool) -> Void)?
        var reentrantPerformedOnShutdown = 0
        var reentrantResultOnShutdown: Bool?
        var observedStateInShutdownCallback: MediaPlaybackState?
        var seek1ShutdownResult: Bool?
        shutdownPlayer.seek(time: 1.0, performSeek: { _, cb in heldShutdown1 = cb }) { finished in
            seek1ShutdownResult = finished
            observedStateInShutdownCallback = shutdownPlayer.playbackState
            shutdownPlayer.seek(time: 2.0, performSeek: { _, _ in
                reentrantPerformedOnShutdown += 1
            }) { reentrantResultOnShutdown = $0 }
        }
        #expect(shutdownPlayer.playbackState == .seeking)
        shutdownPlayer.shutdown()
        #expect(seek1ShutdownResult == false)
        #expect(observedStateInShutdownCallback == .stopped)
        #expect(reentrantResultOnShutdown == false)
        #expect(reentrantPerformedOnShutdown == 0)
        #expect(shutdownPlayer.playbackState == .stopped)
        heldShutdown1?(true)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(shutdownPlayer.playbackState == .stopped)

        // 2. Replace: reentrant seek in cancelled callback cannot survive replacement or restore .seeking.
        let replacePlayer = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { replacePlayer.shutdown() }
        var reentrantPerformedOnReplace = 0
        var reentrantResultOnReplace: Bool?
        var observedStateInReplaceCallback: MediaPlaybackState?
        replacePlayer.seek(time: 1.0, performSeek: { _, _ in }) { _ in
            observedStateInReplaceCallback = replacePlayer.playbackState
            replacePlayer.seek(time: 3.0, performSeek: { _, _ in
                reentrantPerformedOnReplace += 1
            }) { reentrantResultOnReplace = $0 }
        }
        #expect(replacePlayer.playbackState == .seeking)
        replacePlayer.replace(url: fixture("variants.mp4"), options: KSOptions())
        #expect(observedStateInReplaceCallback == .stopped)
        #expect(reentrantResultOnReplace == false)
        #expect(reentrantPerformedOnReplace == 0)
        #expect(replacePlayer.playbackState == .stopped)

        // 3. prepareToPlay: cancelled callback runs AFTER playbackState becomes .idle, so a reentrant
        //    seek never captures .seeking as its saved resume state.
        let preparePlayer = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { preparePlayer.shutdown() }
        var heldPrepareReentrant: (@Sendable (Bool) -> Void)?
        var observedStateInPrepareCallback: MediaPlaybackState?
        var prepareReentrantResult: Bool?
        preparePlayer.seek(time: 1.0, performSeek: { _, _ in }) { _ in
            observedStateInPrepareCallback = preparePlayer.playbackState
            preparePlayer.seek(time: 2.0, performSeek: { _, cb in heldPrepareReentrant = cb }) {
                prepareReentrantResult = $0
            }
        }
        #expect(preparePlayer.playbackState == .seeking)
        preparePlayer.prepareToPlay()
        #expect(observedStateInPrepareCallback == .idle)
        #expect(heldPrepareReentrant != nil)
        heldPrepareReentrant?(true)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(prepareReentrantResult == true)
        #expect(preparePlayer.playbackState == .idle)
    }

    @Test func replacementPreparedBeforeOldSeekCancellationRejectsReentrantSeek() async throws {
        let player = KSAVPlayer(url: fixture("silent.mp4"), options: KSOptions())
        defer { player.shutdown() }
        let replacement = fixture("variants.mp4")
        let replacementOptions = KSOptions()
        var cancellationResults = [Bool]()
        var stateInCancellation: MediaPlaybackState?
        var reentrantResult: Bool?
        var reentrantSeekStarted = false
        player.seek(time: 1, performSeek: { _, _ in }) { result in
            cancellationResults.append(result)
            stateInCancellation = player.playbackState
            player.seek(time: 2, performSeek: { _, _ in reentrantSeekStarted = true }) {
                reentrantResult = $0
            }
        }
        // Submit replace on a worker while main is occupied, then submit
        // prepare on main before the queued replacement can be applied.
        let engine: any MediaPlayerProtocol = player
        let submitted = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            engine.replace(url: replacement, options: replacementOptions)
            submitted.signal()
        }
        let waitForSubmission = { submitted.wait(timeout: .now() + 5) == .success }
        try #require(waitForSubmission())
        player.prepareToPlay()
        #expect(player.player.currentItem == nil)
        try await eventually("old seek cancellation") { !cancellationResults.isEmpty }
        #expect(cancellationResults == [false])
        #expect(stateInCancellation == .idle)
        #expect((player.player.currentItem?.asset as? AVURLAsset)?.url == replacement)
        #expect(reentrantResult == false)
        #expect(!reentrantSeekStarted)

        var newResult: Bool?
        player.seek(time: 1, performSeek: { _, finish in finish(true) }) { newResult = $0 }
        #expect(newResult == true)
    }

    @Test func hlsCustomTransportFollowsSameOriginRedirectWithScopedHeaders() async throws {
        let body = Data("#EXTM3U\n#EXT-X-ENDLIST\n".utf8)
        let outsideRequests = OSAllocatedUnfairLock(initialState: [[String: String]]())
        let outside = try PlaybackHTTPFixture { _, headers in
            outsideRequests.withLock { $0.append(headers) }
            return .init(status: 200, type: "application/vnd.apple.mpegurl", body: body)
        }
        defer { outside.stop() }
        let outsideURL = try await outside.url("/outside.m3u8")
        let finalRequests = OSAllocatedUnfairLock(initialState: [[String: String]]())
        let server = try PlaybackHTTPFixture { path, headers in
            switch path {
            case "/start.m3u8":
                guard headers["authorization"] == "Bearer fixture" else {
                    return .init(status: 401, type: "text/plain", body: Data())
                }
                return .init(status: 302, type: "text/plain", body: Data(), headers: ["Location": "/final.m3u8"])
            case "/outside.m3u8":
                return .init(status: 302, type: "text/plain", body: Data(), headers: ["Location": outsideURL.absoluteString])
            default:
                finalRequests.withLock { $0.append(headers) }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: body)
            }
        }
        defer { server.stop() }
        let start = try await server.url("/start.m3u8")
        let final = try await server.url("/final.m3u8")
        let outsideRedirect = try await server.url("/outside.m3u8")
        let options = KSOptions()
        options.formatContextOptions["tls_verify"] = 0 // Exercise redirect policy for a custom transport.
        options.appendHeader(["Authorization": "Bearer fixture", "X-Playlist-Key": "fixture"])
        let item = MEPlayerItem(url: start, options: options)
        let result = try #require(item.fetchHLSPlaylist(start, options: options, deadline: CACurrentMediaTime() + 5))
        #expect(result.resolved == final)
        #expect(result.text == String(decoding: body, as: UTF8.self))
        #expect(finalRequests.withLock { $0.last?["authorization"] } == "Bearer fixture")
        #expect(finalRequests.withLock { $0.last?["x-playlist-key"] } == "fixture")

        #expect(item.fetchHLSPlaylist(outsideRedirect, options: options, deadline: CACurrentMediaTime() + 5) == nil)
        let crossOriginRequests = outsideRequests.withLock { $0 }
        #expect(crossOriginRequests.isEmpty)

        options.formatContextOptions["max_redirects"] = 0
        #expect(item.fetchHLSPlaylist(start, options: options, deadline: CACurrentMediaTime() + 5) == nil)
    }

    @Test func hlsURLSessionCookieHeaderUsesSetCookieScopeForEachHop() throws {
        let options = KSOptions()
        options.formatContextOptions["cookies"] = """
        matching=one; Domain=.example.test; Path=/media
        hostOnly=two; Path=/
        secure=three; Domain=sub.example.test; Path=/media; Secure
        unrelated=four; Domain=notexample.test; Path=/
        wrongPath=five; Domain=example.test; Path=/media-private
        expired=six; Path=/; Expires=Sat, 01 Jan 2000 00:00:00 GMT
        deleted=seven; Path=/; Max-Age=0
        """
        let root = try #require(URL(string: "https://sub.example.test/master.m3u8"))
        let variant = try #require(URL(string: "https://sub.example.test/media/variant.m3u8"))
        #expect(options.httpPlaylistHeaders(for: variant, rootURL: root)["Cookie"] == "matching=one; hostOnly=two; secure=three")

        let siblingPath = try #require(URL(string: "https://sub.example.test/mediastore/variant.m3u8"))
        #expect(options.httpPlaylistHeaders(for: siblingPath, rootURL: root)["Cookie"] == "hostOnly=two")

        let httpRoot = try #require(URL(string: "http://sub.example.test/master.m3u8"))
        let httpVariant = try #require(URL(string: "http://sub.example.test/media/variant.m3u8"))
        #expect(options.httpPlaylistHeaders(for: httpVariant, rootURL: httpRoot)["Cookie"] == "matching=one; hostOnly=two")

        let anotherOrigin = try #require(URL(string: "https://sub.example.test:8443/media/variant.m3u8"))
        #expect(options.httpPlaylistHeaders(for: anotherOrigin, rootURL: root)["Cookie"] == nil)
    }

    @Test func hlsDiscontinuityFetchEnforcesRootPolicyAndScopesHeadersByOrigin() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }

        let mediaPlaylistText = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\nseg0.ts\n#EXT-X-DISCONTINUITY\n#EXTINF:1.0,\nseg1.ts\n#EXT-X-ENDLIST\n"
        let localSecretURL = directory.appendingPathComponent("secret.m3u8")
        try Data(mediaPlaylistText.utf8).write(to: localSecretURL)
        let localMasterURL = directory.appendingPathComponent("master.m3u8")
        try Data("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100000\nsecret.m3u8\n".utf8).write(to: localMasterURL)

        let originRequests = OSAllocatedUnfairLock(initialState: [(path: String, headers: [String: String])]())
        let crossOriginRequests = OSAllocatedUnfairLock(initialState: [(path: String, headers: [String: String])]())

        let crossOriginServer = try PlaybackHTTPFixture { path, headers in
            crossOriginRequests.withLock { $0.append((path, headers)) }
            return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(mediaPlaylistText.utf8))
        }
        defer { crossOriginServer.stop() }
        let crossVariantURL = try await crossOriginServer.url("/cross.m3u8")
        let crossRedirectTargetURL = try await crossOriginServer.url("/redirect-target.m3u8")

        let originServer = try PlaybackHTTPFixture { path, headers in
            originRequests.withLock { $0.append((path, headers)) }
            if path == "/redirect-to-cross.m3u8" {
                return .init(status: 302, type: "text/plain", body: Data(),
                             headers: ["Location": crossRedirectTargetURL.absoluteString])
            }
            if path == "/redirect-to-file.m3u8" {
                return .init(status: 302, type: "text/plain", body: Data(),
                             headers: ["Location": localSecretURL.absoluteString])
            }
            return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(mediaPlaylistText.utf8))
        }
        defer { originServer.stop() }
        let originMasterURL = try await originServer.url("/master.m3u8")
        let originVariantURL = try await originServer.url("/variant.m3u8")
        let originRedirectURL = try await originServer.url("/redirect-to-cross.m3u8")
        let originFileRedirectURL = try await originServer.url("/redirect-to-file.m3u8")

        // 1. Canonical origin normalization (scheme, host case, default port).
        #expect(KSHTTPHeaderSanitizer.isSameOrigin(
            try #require(URL(string: "http://Example.COM:80/a.m3u8")),
            try #require(URL(string: "http://example.com/b.m3u8"))
        ))
        #expect(KSHTTPHeaderSanitizer.isSameOrigin(
            try #require(URL(string: "https://Example.COM:443/a.m3u8")),
            try #require(URL(string: "https://example.com/b.m3u8"))
        ))
        #expect(!KSHTTPHeaderSanitizer.isSameOrigin(originMasterURL, crossVariantURL))
        #expect(!KSHTTPHeaderSanitizer.isSameOrigin(
            try #require(URL(string: "http://example.com/a.m3u8")),
            try #require(URL(string: "https://example.com/a.m3u8"))
        ))

        // 2. Policy & master variant filtering block http->file and file->http pivots.
        #expect(!hlsAllowsPlaylistURL(localSecretURL, forRootURL: originMasterURL))
        #expect(hlsAllowsPlaylistURL(originVariantURL, forRootURL: originMasterURL))
        #expect(!hlsAllowsPlaylistURL(originVariantURL, forRootURL: localMasterURL))
        #expect(hlsAllowsPlaylistURL(localSecretURL, forRootURL: localMasterURL))

        let hostileRemoteMaster = """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=100000
        \(localSecretURL.absoluteString)
        #EXT-X-STREAM-INF:BANDWIDTH=200000
        variant.m3u8
        """
        #expect(hlsMediaPlaylistURLs(inMaster: hostileRemoteMaster, relativeTo: originMasterURL, rootURL: originMasterURL) == [originVariantURL])

        let hostileLocalMaster = """
        #EXTM3U
        #EXT-X-STREAM-INF:BANDWIDTH=100000
        \(originVariantURL.absoluteString)
        #EXT-X-STREAM-INF:BANDWIDTH=200000
        secret.m3u8
        """
        #expect(hlsMediaPlaylistURLs(inMaster: hostileLocalMaster, relativeTo: localMasterURL, rootURL: localMasterURL) == [localSecretURL])

        // 3. Configure origin-scoped credentials/Referer/custom API key.
        let options = KSOptions()
        options.userAgent = "KankanTestUA"
        options.referer = "https://origin.referer.test/"
        options.appendHeader([
            "Authorization": "Bearer top-secret",
            "Cookie": "sid=secret-cookie",
            "Referer": "https://origin.referer.test/",
            "X-API-Key": "api-secret-key",
            "User-Agent": "KankanTestUA",
        ])

        // Verify inputFormatOptions pins protocol_whitelist to rootURL and scopes headers.
        let pinnedRemoteForFile = options.inputFormatOptions(for: localSecretURL, rootURL: originMasterURL)
        #expect(pinnedRemoteForFile["protocol_whitelist"] as? String == KSHTTPHeaderSanitizer.remoteProtocols)
        #expect(pinnedRemoteForFile["referer"] == nil)

        let pinnedLocalForHTTP = options.inputFormatOptions(for: originVariantURL, rootURL: localMasterURL)
        #expect(pinnedLocalForHTTP["protocol_whitelist"] as? String == KSHTTPHeaderSanitizer.localProtocols)
        #expect(pinnedLocalForHTTP["referer"] == nil)

        let sameOriginOpts = options.inputFormatOptions(for: originVariantURL, rootURL: originMasterURL)
        #expect(sameOriginOpts["max_redirects"] == nil)
        #expect((sameOriginOpts["headers"] as? String)?.contains("Authorization: Bearer top-secret") == true)

        let crossOriginOpts = options.inputFormatOptions(for: crossVariantURL, rootURL: originMasterURL)
        #expect(crossOriginOpts["referer"] == nil)
        let crossHeaderText = crossOriginOpts["headers"] as? String ?? ""
        #expect(!crossHeaderText.contains("Authorization"))
        #expect(!crossHeaderText.contains("Cookie"))
        #expect(!crossHeaderText.contains("Referer"))
        #expect(!crossHeaderText.contains("X-API-Key"))

        let remoteItem = MEPlayerItem(url: originMasterURL, options: options)
        let localItem = MEPlayerItem(url: localMasterURL, options: options)
        let deadline = CACurrentMediaTime() + 5

        // 4. Remote-to-local policy blocks the file.
        #expect(remoteItem.fetchHLSPlaylist(localSecretURL, options: options, deadline: deadline) == nil)

        // 5. Local-to-remote policy blocks the HTTP request.
        #expect(localItem.fetchHLSPlaylist(originVariantURL, options: options, deadline: deadline) == nil)
        #expect(originRequests.withLock { $0.isEmpty })

        // 6. Same-origin variant retains headers on the wire.
        let sameOriginFetch = try #require(remoteItem.fetchHLSPlaylist(originVariantURL, options: options, deadline: deadline))
        #expect(sameOriginFetch.text.contains("#EXT-X-DISCONTINUITY"))
        let sameReq = try #require(originRequests.withLock { $0.first { $0.path == "/variant.m3u8" } })
        #expect(sameReq.headers["authorization"] == "Bearer top-secret")
        #expect(sameReq.headers["cookie"] == "sid=secret-cookie")
        #expect(sameReq.headers["referer"] == "https://origin.referer.test/")
        #expect(sameReq.headers["x-api-key"] == "api-secret-key")

        // 7. Cross-origin variant strips credentials/Referer/custom API key.
        let crossOriginFetch = try #require(remoteItem.fetchHLSPlaylist(crossVariantURL, options: options, deadline: deadline))
        #expect(crossOriginFetch.text.contains("#EXT-X-DISCONTINUITY"))
        let crossReq = try #require(crossOriginRequests.withLock { $0.first { $0.path == "/cross.m3u8" } })
        #expect(crossReq.headers["authorization"] == nil)
        #expect(crossReq.headers["cookie"] == nil)
        #expect(crossReq.headers["referer"] == nil)
        #expect(crossReq.headers["x-api-key"] == nil)
        #expect(crossReq.headers["user-agent"]?.contains("KankanTestUA") == true)

        // 8. Real HTTP redirect checks:
        //    8a. Same-origin 302 redirect to cross-origin server strips credentials/Referer/custom API key.
        let redirectedFetch = try #require(remoteItem.fetchHLSPlaylist(originRedirectURL, options: options, deadline: deadline))
        #expect(redirectedFetch.resolved == crossRedirectTargetURL)
        let redirectTargetReq = try #require(crossOriginRequests.withLock { $0.first { $0.path == "/redirect-target.m3u8" } })
        #expect(redirectTargetReq.headers["authorization"] == nil)
        #expect(redirectTargetReq.headers["cookie"] == nil)
        #expect(redirectTargetReq.headers["referer"] == nil)
        #expect(redirectTargetReq.headers["x-api-key"] == nil)
        #expect(redirectTargetReq.headers["user-agent"]?.contains("KankanTestUA") == true)

        //    8b. Same-origin 302 redirect attempting a scheme pivot to file:// is refused.
        #expect(remoteItem.fetchHLSPlaylist(originFileRedirectURL, options: options, deadline: deadline) == nil)
    }
}

private final class MockPiPController: KSPictureInPictureController {
    var mockActive = false
    private(set) var stopPictureInPictureCallCount = 0
    override var isPictureInPictureActive: Bool { mockActive }
    override var isPictureInPicturePossible: Bool { true }
    override func startPictureInPicture() {}
    override func stopPictureInPicture() {
        stopPictureInPictureCallCount += 1
        mockActive = false
    }
}

private final class MockPiPAVPlayer: KSAVPlayer {
    let mockController = MockPiPController(contentSource: .init(playerLayer: AVPlayerLayer()))
    override var pipController: KSPictureInPictureController? { mockController }
}


struct VolumeBoostPCMTests {
    @Test func tapScalesOnlyTheFramesReturnedByCoreAudio() throws {
        let gain = try #require(VolumeBoostGain())
        gain.value = 1.5
        let tap = try #require(VolumeBoostTap(gain: gain))
        let storage = MTAudioProcessingTapGetStorage(tap.audioTap).assumingMemoryBound(to: TapStorage.self)
        let format = try #require(AVAudioFormat(commonFormat: .pcmFormatFloat32,
                                               sampleRate: 48_000, channels: 2, interleaved: true))
        let intFormat = try #require(AVAudioFormat(commonFormat: .pcmFormatInt16,
                                                  sampleRate: 48_000, channels: 2, interleaved: true))
        var samples: [Float] = [0.25, -0.25, 0.4, -0.4]
        withExtendedLifetime(tap) {
            samples.withUnsafeMutableBytes { bytes in
                var list = AudioBufferList(mNumberBuffers: 1, mBuffers:
                    AudioBuffer(mNumberChannels: 2, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress))
                storage.pointee.setFormat(intFormat.streamDescription.pointee)
                storage.pointee.apply(to: &list, frames: 2)
                storage.pointee.setFormat(format.streamDescription.pointee)
                storage.pointee.apply(to: &list, frames: 0)
                storage.pointee.apply(to: &list, frames: 1)
            }
        }
        #expect(samples == [0.375, -0.375, 0.4, -0.4])
        gain.value = .nan
        #expect(gain.value == 1)
        #expect(softClipBoostSample(.nan) == 0)
    }

    @Test func tapFinalizationReleasesGain() throws {
        weak var retainedGain: VolumeBoostGain?
        try autoreleasepool {
            var gain = VolumeBoostGain()
            let tap = try #require(gain.flatMap { VolumeBoostTap(gain: $0) })
            retainedGain = gain
            gain = nil
            withExtendedLifetime(tap) {
                #expect(retainedGain != nil)
            }
        }
        #expect(retainedGain == nil)
    }

    @Test @MainActor func nonFiniteSoftwareGainReturnsToUnity() {
        let engine = AudioEnginePlayer()
        let renderer = AudioRendererPlayer()
        let options = KSOptions()
        options.videoDisable = true
        let player = KSMEPlayer(url: fixture("unused.mp4"), options: options, audioOutput: renderer)
        for gain: Float in [.nan, .infinity, -.infinity] {
            engine.softwareGain = 2
            engine.softwareGain = gain
            #expect(engine.softwareGain == 1)

            renderer.softwareGain = 2
            renderer.softwareGain = gain
            #expect(renderer.softwareGain == 1)

            player.setSoftwareGain(2)
            #expect(renderer.softwareGain == 2)
            player.setSoftwareGain(gain)
            #expect(renderer.softwareGain == 1)
        }
    }

    @Test func boostsIntegerRendererPCM() throws {
        let int16 = try #require(AVAudioFormat(commonFormat: .pcmFormatInt16,
                                              sampleRate: 48_000, channels: 2, interleaved: true))
        let frame16 = AudioFrame(dataSize: 4, audioFormat: int16)
        frame16.numberOfSamples = 1
        let plane16 = try #require(frame16.data.first ?? nil)
        plane16.withMemoryRebound(to: Int16.self, capacity: 2) { samples in
            samples[0] = 4_000
            samples[1] = -4_000
        }
        frame16.applySoftwareGain(2)
        plane16.withMemoryRebound(to: Int16.self, capacity: 2) { samples in
            #expect(samples[0] == 8_000)
            #expect(samples[1] == -8_000)
        }

        let int32 = try #require(AVAudioFormat(commonFormat: .pcmFormatInt32,
                                              sampleRate: 48_000, channels: 1, interleaved: false))
        let frame32 = AudioFrame(dataSize: 4, audioFormat: int32)
        frame32.numberOfSamples = 1
        let plane32 = try #require(frame32.data.first ?? nil)
        plane32.withMemoryRebound(to: Int32.self, capacity: 1) { $0[0] = .min }
        frame32.applySoftwareGain(2)
        plane32.withMemoryRebound(to: Int32.self, capacity: 1) { samples in
            #expect(samples[0] <= -2_000_000_000)
        }
    }
}
