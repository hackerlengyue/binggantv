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
    let deadline = ContinuousClock.now + .seconds(20)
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
    private let openGate: DispatchSemaphore?
    var isOpen: Bool { lock.withLock { opened } }
    var isFinished: Bool { lock.withLock { finished } }
    var error: NSError? { lock.withLock { failure } }
    var bitrateChanges: Int { lock.withLock { adaptations } }

    init(holdOpen: Bool = false) {
        openGate = holdOpen ? DispatchSemaphore(value: 0) : nil
    }

    func releaseOpen() { openGate?.signal() }

    func sourceDidOpened(_ item: MEPlayerItem) {
        lock.withLock { opened = true }
        _ = openGate?.wait(timeout: .now() + 30)
    }
    func sourceDidFinished(_: MEPlayerItem) { lock.withLock { finished = true } }
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { lock.withLock { failure = error } }
    func sourceDidChange(_: MEPlayerItem, loadingState: LoadingState) {}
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
            DispatchQueue.global().async {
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
        try await eventually { player.isReadyToPlay && player.loadState == .playable && player.currentPlaybackTime > 0 }
        #expect(player.duration < options.preferredForwardBufferDuration)
        #expect(player.bufferingProgress == 100)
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
}
