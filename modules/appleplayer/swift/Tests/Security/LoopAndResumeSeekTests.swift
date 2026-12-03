import AVFoundation
import Libavformat
import Libavutil
import Testing
@testable import KSPlayer

@MainActor
@Suite(.mediaFixture)
struct LoopAndResumeSeekTests {
    @Test func seamlessLoopResumesDemuxAndCapacityMonitorWithSubtitles() async throws {
        let url = fixture("loop-subtitles.mp4")
        let input = LoopInput(data: try Data(contentsOf: url))
        let options = LoopOptions(input: input)
        options.isLoopPlay = true
        options.hardwareDecode = false
        let item = MEPlayerItem(url: url, options: options)
        defer {
            item.shutdown()
            input.releaseRewind()
        }
        let probe = PlaybackProbe(onOpen: { input.enableRewindGate() })
        item.delegate = probe
        item.prepareToPlay()

        for cycle in 1 ... 3 {
            // Hold demux at the first read of the next pass so it cannot reach
            // EOF again before the render queues for this pass have drained.
            try await waitFor("demux rewind for cycle \(cycle)") { input.rewindCount == cycle }
            let tracks = try #require(Mirror(reflecting: item).descendant("allPlayerItemTracks") as? [any PlayerItemTrackProtocol])
            #expect(Set(tracks.map(\.mediaType)) == [.video, .audio, .subtitle])
            #expect(tracks.allSatisfy { $0.isLoopModel }, "loop flags at rewind \(cycle)")

            options.maxBufferDuration = 0
            try await waitFor("full buffers pause cycle \(cycle)") {
                sourceState(of: item) == .paused &&
                    tracks.filter { $0.mediaType != .subtitle }.allSatisfy { $0.packetCount == 0 && $0.frameCount > 0 }
            }

            try await waitFor("render completion for cycle \(cycle)") {
                guard probe.finishes < cycle else { return true }
                while item.getVideoOutputRender(force: true) != nil {}
                while item.getAudioOutputRender() != nil {}
                return false
            }
            #expect(probe.finishes == cycle)

            // Demux is still gated, so these observations are from the loop
            // callback before the next pass changes these values again.
            #expect(sourceState(of: item) == .reading, "paused demux resumes on cycle \(cycle)")
            #expect(tracks.allSatisfy { !$0.isLoopModel }, "reset every track on cycle \(cycle)")
            let capacityUpdates = probe.capacityUpdates
            try await waitFor("capacity timer after cycle \(cycle)") {
                probe.capacityUpdates > capacityUpdates
            }
            input.releaseRewind()
        }
    }

    @Test func seamlessLoopPreservesNextCycleSubtitlesWhileCurrentCycleSearches() throws {
        let (assetTrack, track) = try makeSubtitleTrack()
        defer { track.shutdown() }
        track.decode()

        // Loop 1's cue is decoded and waiting for the renderer.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 10, duration: 1, text: "loop one"))
        let currentCycleFrame = try #require(track.outputRenderQueue.peek())
        #expect(currentCycleFrame.part.text?.string == "loop one")

        // EOF: the demuxer flags every track for the next cycle and rewinds
        // while Loop 1's cue still waits for render.
        track.isLoopModel = true
        // Loop 2's first cue must not be decoded into (and sorted ahead of)
        // Loop 1's queued cue.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 0, duration: 1, text: "loop two"))
        #expect(track.outputRenderQueue.count == 1)
        #expect(track.outputRenderQueue.peek() === currentCycleFrame)

        // The renderer consumes Loop 1's cue; the loop callback then resets
        // loop mode and drains the buffered next-cycle cue.
        #expect(track.getOutputRender() === currentCycleFrame)
        track.isLoopModel = false
        let nextCycleFrame = try #require(track.getOutputRender())
        #expect(nextCycleFrame.part.text?.string == "loop two")
    }

    @Test(arguments: [false, true], [false, true])
    func syncDecodeLoopCompletesMultipleCyclesWithoutStalling(syncDecodeVideo: Bool, syncDecodeAudio: Bool) async throws {
        let url = fixture("loop-subtitles.mp4")
        let input = LoopInput(data: try Data(contentsOf: url))
        let options = LoopOptions(input: input)
        options.isLoopPlay = true
        options.hardwareDecode = false
        options.syncDecodeVideo = syncDecodeVideo
        options.syncDecodeAudio = syncDecodeAudio
        let item = MEPlayerItem(url: url, options: options)
        defer {
            item.shutdown()
            input.releaseRewind()
        }
        let probe = PlaybackProbe()
        item.delegate = probe
        item.prepareToPlay()

        // Generous deadline: three passes over the fixture, drained by hand.
        // Every pass must render fresh frames whose timestamps restart, not
        // just repeat the completion callback.
        var videoTimestamps = [TimeInterval]()
        var audioTimestamps = [TimeInterval]()
        try await waitFor("three looped cycles") {
            while let frame = item.getVideoOutputRender(force: true) {
                videoTimestamps.append(frame.seconds)
            }
            while let frame = item.getAudioOutputRender() {
                audioTimestamps.append(frame.seconds)
            }
            return probe.finishes >= 3
        }
        #expect(probe.finishes >= 3)

        // A loop shows up as a large backwards jump between two consecutively
        // rendered frames. The frame right after the jump is the new cycle's
        // first frame, so it must restart near the first cycle's start.
        let firstVideoTimestamp = try #require(videoTimestamps.first)
        let videoResets = timelineResets(videoTimestamps)
        #expect(videoResets.count >= 2, "each loop cycle must restart the video timeline")
        for (index, reset) in videoResets.enumerated() {
            #expect(
                abs(reset - firstVideoTimestamp) < 0.5,
                "video cycle \(index + 2) must restart the timeline (got \(reset), expected \(firstVideoTimestamp))"
            )
        }

        let firstAudioTimestamp = try #require(audioTimestamps.first)
        let audioResets = timelineResets(audioTimestamps)
        #expect(audioResets.count >= 2, "each loop cycle must restart the audio timeline")
        for (index, reset) in audioResets.enumerated() {
            #expect(
                abs(reset - firstAudioTimestamp) < 0.5,
                "audio cycle \(index + 2) must restart the timeline (got \(reset), expected \(firstAudioTimestamp))"
            )
        }
        // Every cycle must have rendered frames, not just completion callbacks.
        #expect(videoTimestamps.count >= 3, "every cycle must render video frames")
        #expect(audioTimestamps.count >= 3, "every cycle must render audio frames")
    }

    /// Returns the first timestamp after each backwards jump larger than a
    /// second: a restart of the looped timeline.
    private func timelineResets(_ timestamps: [TimeInterval]) -> [TimeInterval] {
        zip(timestamps, timestamps.dropFirst()).compactMap { previous, next in
            previous - next > 1 ? next : nil
        }
    }

    @Test func seekDuringLoopHandoffDiscardsTheBufferedNextCyclePackets() throws {
        let (assetTrack, track) = try makeSubtitleTrack()
        defer { track.shutdown() }
        track.decode()
        track.isLoopModel = true
        for index in 0 ..< 4 {
            track.putPacket(packet: try subtitlePacket(assetTrack, at: Double(index), duration: 0.5, text: "old \(index)"))
        }

        let handoffReachedDecoder = DispatchSemaphore(value: 0)
        let seekFlushed = DispatchSemaphore(value: 0)
        let pauseState = NSLock()
        var pausedOnce = false
        track.loopHandoffWillDecode = { _ in
            let shouldPause = pauseState.withLock { () -> Bool in
                guard !pausedOnce else { return false }
                pausedOnce = true
                return true
            }
            guard shouldPause else { return }
            handoffReachedDecoder.signal()
            _ = seekFlushed.wait(timeout: .now() + 20)
        }
        defer { track.loopHandoffWillDecode = nil }

        let trackBox = SubtitleTrackBox(track)
        let handoffFinished = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            trackBox.track.isLoopModel = false
            handoffFinished.signal()
        }

        try #require(handoffReachedDecoder.wait(timeout: .now() + 20) == .success, "Handoff never reached the decoder")
        // A seek replaces the timeline while the handoff is about to decode
        // the old cycle's packets: none of them may reach the new queue.
        track.flushDecodedFrames(seekTarget: 0)
        seekFlushed.signal()
        try #require(handoffFinished.wait(timeout: .now() + 20) == .success, "Handoff stalled after the seek")

        #expect(track.outputRenderQueue.count == 0, "Old loop packets leaked into the seeked timeline")

        // The new timeline still decodes normally.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 5, duration: 1, text: "new"))
        let frame = try #require(track.getOutputRender())
        #expect(frame.part.text?.string == "new")
        #expect(track.outputRenderQueue.count == 0)
    }

    @Test func seekBeforeTheLoopHandoffTransitionKeepsTheSeeksFlush() throws {
        let (assetTrack, track) = try makeSubtitleTrack()
        defer { track.shutdown() }
        track.decode()
        let decoder = FlushCountingDecoder()
        track.decoderMap[assetTrack.trackID] = decoder

        // Buffer the next cycle's packets while the current cycle still
        // renders.
        track.isLoopModel = true
        for index in 0 ..< 4 {
            track.putPacket(packet: try subtitlePacket(assetTrack, at: Double(index), duration: 0.5, text: "old \(index)"))
        }

        let handoffReachedTransition = DispatchSemaphore(value: 0)
        let seekFlushed = DispatchSemaphore(value: 0)
        track.loopHandoffWillTransition = {
            handoffReachedTransition.signal()
            _ = seekFlushed.wait(timeout: .now() + 20)
        }
        defer { track.loopHandoffWillTransition = nil }

        let trackBox = SubtitleTrackBox(track)
        let handoffFinished = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            trackBox.track.isLoopModel = false
            handoffFinished.signal()
        }

        try #require(handoffReachedTransition.wait(timeout: .now() + 20) == .success, "Handoff never reached the state transition")
        // A seek lands after the handoff's generation check but before its
        // `.flush` -> `.decoding` transition. The handoff must not consume
        // the newer seek's flush.
        track.flushDecodedFrames(seekTarget: 0)
        seekFlushed.signal()
        try #require(handoffFinished.wait(timeout: .now() + 20) == .success, "Handoff stalled after the seek")

        #expect(codecState(of: track) == .flush, "The stale handoff must leave the newer seek's flush intact")
        #expect(track.outputRenderQueue.count == 0, "Old loop packets leaked into the seeked timeline")

        // The seeked timeline flushes the codec before its first packet
        // reaches the decoder.
        let flushesBefore = decoder.flushes
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 5, duration: 1, text: "new"))
        #expect(decoder.flushes == flushesBefore + 1, "The seek's codec flush must still run for its first packet")
        #expect(decoder.decodedPackets == 1)
        #expect(codecState(of: track) == .decoding)
    }

    private func codecState(of track: SyncPlayerItemTrack<SubtitleFrame>) -> MECodecState? {
        var mirror: Mirror? = Mirror(reflecting: track)
        while let current = mirror {
            if let state = current.descendant("_state") as? MECodecState {
                return state
            }
            mirror = current.superclassMirror
        }
        return nil
    }

    private func makeSubtitleTrack(containerStart: TimeInterval = 0) throws -> (FFmpegAssetTrack, SyncPlayerItemTrack<SubtitleFrame>) {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_SUBRIP
        let assetTrack = try #require(FFmpegAssetTrack(codecpar: parameters))
        assetTrack.timebase = Timebase(num: 1, den: 1000)
        assetTrack.startTime = CMTime(value: Int64((containerStart * 1000).rounded()), timescale: 1000)
        let options = KSOptions()
        options.isAccurateSeek = true
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        return (assetTrack, track)
    }

    private func subtitlePacket(_ assetTrack: FFmpegAssetTrack, at seconds: TimeInterval, duration: TimeInterval, text: String) throws -> Packet {
        let packet = Packet()
        let corePacket = try #require(packet.corePacket)
        let payload = Array("\(text)\n".utf8)
        try #require(av_new_packet(corePacket, Int32(payload.count)) == 0)
        let data = try #require(corePacket.pointee.data)
        payload.withUnsafeBufferPointer { bytes in
            if let base = bytes.baseAddress {
                data.update(from: base, count: bytes.count)
            }
        }
        corePacket.pointee.pts = Int64((seconds * 1000).rounded())
        corePacket.pointee.dts = corePacket.pointee.pts
        corePacket.pointee.duration = Int64((duration * 1000).rounded())
        packet.assetTrack = assetTrack
        return packet
    }

    @Test func initialMPEGTSResumeUsesAByteOffset() async throws {
        let (clock, frame) = try await firstAudioFrame(startPlayTime: 0.55)
        #expect(abs(clock - 0.55) < 0.000_001)
        // This fixture starts at 1.4 seconds. The estimated byte offset lands
        // before the PES at byte 4512, which starts at PTS 2.125333.
        #expect(frame.position == 4512)
        #expect(abs(frame.seconds - 2.125_333) < 0.000_001)
    }

    @Test(arguments: [Double.infinity, .nan, -.infinity, -1, 0])
    func invalidInitialMPEGTSResumeStartsAtBeginning(startPlayTime: Double) async throws {
        let (clock, frame) = try await firstAudioFrame(startPlayTime: startPlayTime)
        #expect(clock == 0)
        #expect(frame.position == 564)
        #expect(abs(frame.seconds - 1.4) < 0.000_001)
    }

    private func firstAudioFrame(startPlayTime: Double) async throws -> (Double, AudioFrame) {
        let options = KSOptions()
        options.startPlayTime = startPlayTime
        let item = MEPlayerItem(url: fixture("german.ts"), options: options)
        defer { item.shutdown() }
        let probe = PlaybackProbe()
        item.delegate = probe
        item.prepareToPlay()
        try await waitFor("MPEG-TS capacity monitor") { probe.capacityUpdates > 0 }
        #expect(options.formatName == "mpegts")
        var firstFrame: AudioFrame?
        try await waitFor("first MPEG-TS audio frame") {
            firstFrame = item.getAudioOutputRender()
            return firstFrame != nil || probe.finishes > 0
        }
        return (item.currentPlaybackTime, try #require(firstFrame))
    }

    private func fixture(_ name: String) -> URL {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
    }

    private func sourceState(of item: MEPlayerItem) -> MESourceState? {
        Mirror(reflecting: item).descendant("state") as? MESourceState
    }

    private func waitFor(_ description: String, until matches: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while !matches() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
            try await Task.sleep(for: .milliseconds(5))
        }
    }
}

private final class PlaybackProbe: MEPlayerDelegate {
    private let onOpen: () -> Void
    private(set) var capacityUpdates = 0
    private(set) var finishes = 0

    init(onOpen: @escaping () -> Void = {}) {
        self.onOpen = onOpen
    }

    func sourceDidOpened(_ item: MEPlayerItem) { onOpen() }

    func sourceDidChange(_: MEPlayerItem, loadingState: LoadingState) { capacityUpdates += 1 }
    func sourceDidFinished(_: MEPlayerItem) { finishes += 1 }
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { Issue.record("Demux failed: \(error)") }
    func sourceDidChange(oldBitRate: Int64, newBitrate: Int64) {}
}

private final class SubtitleTrackBox: @unchecked Sendable {
    let track: SyncPlayerItemTrack<SubtitleFrame>

    init(_ track: SyncPlayerItemTrack<SubtitleFrame>) {
        self.track = track
    }
}

/// Records codec flushes/decodes without touching a real codec, so a test can
/// tell whether a seek's `.flush` state reached the next packet.
private final class FlushCountingDecoder: DecodeProtocol {
    private let lock = NSLock()
    private var flushCount = 0
    private var decodeCount = 0

    var flushes: Int { lock.withLock { flushCount } }
    var decodedPackets: Int { lock.withLock { decodeCount } }

    func decode() {}

    func decodeFrame(from _: Packet, completionHandler _: @escaping (Result<MEFrame, Error>) -> Void) {
        lock.withLock { decodeCount += 1 }
    }

    func doFlushCodec() {
        lock.withLock { flushCount += 1 }
    }

    func shutdown() {}
}

private final class LoopOptions: KSOptions {
    let input: LoopInput

    init(input: LoopInput) {
        self.input = input
        super.init()
    }

    override func process(url: URL) -> AbstractAVIOContext? { input }
    override func videoFrameMaxCount(fps: Float, naturalSize: CGSize, isLive: Bool) -> UInt8 { 64 }
    override func audioFrameMaxCount(fps: Float, channelCount: Int) -> UInt8 { 128 }
}

private final class LoopInput: AbstractAVIOContext {
    private let data: Data
    private var position = 0
    private var gateEnabled = false
    private let rewindLock = NSLock()
    private var rewinds = 0
    private let rewindGate = DispatchSemaphore(value: 0)

    init(data: Data) {
        self.data = data
        super.init(bufferSize: 4096)
    }

    var rewindCount: Int { rewindLock.withLock { rewinds } }

    // Called on the demux queue after FFmpeg's initial format probing.
    func enableRewindGate() { gateEnabled = true }
    func releaseRewind() { rewindGate.signal() }

    override func read(buffer: UnsafePointer<UInt8>?, size: Int32) -> Int32 {
        guard let buffer, position < data.count else { return AVError.eof.code }
        let end = min(position + Int(size), data.count)
        data.copyBytes(to: UnsafeMutablePointer(mutating: buffer), from: position ..< end)
        let count = end - position
        position = end
        return Int32(count)
    }

    override func seek(offset: Int64, whence: Int32) -> Int64 {
        guard whence == SEEK_SET, (0 ... Int64(data.count)).contains(offset) else { return -1 }
        let target = Int(offset)
        // The fast-start fixture has interleaved packets. Only a rewind to a
        // new playback pass crosses from the second half into the first.
        if gateEnabled, position > data.count / 2, target < data.count / 2 {
            rewindLock.withLock { rewinds += 1 }
            _ = rewindGate.wait(timeout: .now() + 30)
        }
        position = target
        return offset
    }

    override func fileSize() -> Int64 { Int64(data.count) }
}
