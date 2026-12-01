import AVFoundation
import Libavformat
import Network
import Testing
@testable import KSPlayer

private func fixture(_ name: String) -> URL {
    URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
}

@MainActor
private func eventually(_ matches: () -> Bool) async throws {
    let deadline = ContinuousClock.now + .seconds(5)
    while !matches() {
        try #require(ContinuousClock.now < deadline)
        try await Task.sleep(for: .milliseconds(10))
    }
}

private final class SourceProbe: MEPlayerDelegate {
    private let lock = NSLock()
    private var opened = false
    private var finished = false
    private var failure: NSError?
    private var adaptations = 0
    var isOpen: Bool { lock.withLock { opened } }
    var isFinished: Bool { lock.withLock { finished } }
    var error: NSError? { lock.withLock { failure } }
    var bitrateChanges: Int { lock.withLock { adaptations } }

    func sourceDidOpened(_ item: MEPlayerItem) { lock.withLock { opened = true } }
    func sourceDidFinished() { lock.withLock { finished = true } }
    func sourceDidFailed(error: NSError?) { lock.withLock { failure = error } }
    func sourceDidChange(loadingState: LoadingState) {}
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

private final class PlaybackHTTPFixture {
    struct Response {
        let status: Int
        var type = "text/plain"
        var body = Data()
    }

    private let queue = DispatchQueue(label: "PlaybackHTTPFixture")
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

@MainActor
private final class LayerProbe: KSPlayerLayerDelegate {
    var error: Error?
    func player(layer: KSPlayerLayer, finish error: Error?) { self.error = error }
    func player(layer: KSPlayerLayer, state: KSPlayerState) {}
    func player(layer: KSPlayerLayer, currentTime: TimeInterval, totalTime: TimeInterval) {}
    func player(layer: KSPlayerLayer, bufferedCount: Int, consumeTime: TimeInterval) {}
}

@MainActor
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

    @Test func manualAudioSurvivesABRVideoSwitch() async throws {
        let options = AdaptationOptions()
        options.hardwareDecode = false
        options.videoAdaptable = true
        options.syncDecodeVideo = true
        options.maxBufferDuration = 0
        let item = MEPlayerItem(url: fixture("variants.mp4"), options: options)
        defer { item.shutdown() }
        let probe = SourceProbe()
        item.delegate = probe
        item.prepareToPlay()
        try await eventually { probe.isOpen }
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
}
