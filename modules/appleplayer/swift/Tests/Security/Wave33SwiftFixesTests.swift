import AudioToolbox
import AVFoundation
import Libavformat
import Testing
@testable import KSPlayer

@MainActor
struct Wave33SwiftFixesTests {
    @Test(arguments: [0, 100])
    func subtitleCuesUseTheContainerClock(containerStart: Int64) throws {
        let context = try #require(avformat_alloc_context())
        defer { avformat_free_context(context) }
        let stream = try #require(avformat_new_stream(context, nil))
        stream.pointee.codecpar.pointee.codec_type = AVMEDIA_TYPE_SUBTITLE
        stream.pointee.codecpar.pointee.codec_id = AV_CODEC_ID_SUBRIP
        stream.pointee.time_base = AVRational(num: 1, den: 1000)
        let elapsed: Int64 = containerStart == 0 ? 30 : 5
        stream.pointee.start_time = (containerStart + elapsed) * 1000
        let track = try #require(FFmpegAssetTrack(stream: stream, containerStartTime: CMTime(value: containerStart, timescale: 1),
                                                  selectionChanged: {}))
        let decoder = SubtitleDecode(assetTrack: track, options: KSOptions())
        let packet = Packet()
        let core = try #require(packet.corePacket)
        try #require(av_new_packet(core, 1) == 0)
        core.pointee.data[0] = 65
        core.pointee.pts = stream.pointee.start_time
        core.pointee.duration = 2000
        packet.assetTrack = track
        var cue: SubtitlePart?
        decoder.decodeFrame(from: packet) { result in
            cue = (try? result.get() as? SubtitleFrame)?.part
        }
        let part = try #require(cue)
        #expect(part.start == Double(elapsed))
        #expect(part.end == Double(elapsed + 2))
    }

    @Test func avPlayerPlaysThroughTwoLoopBoundaries() async throws {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/silent.mp4")
        let options = KSOptions()
        options.isLoopPlay = true
        let player = KSAVPlayer(url: url, options: options)
        defer { player.shutdown() }
        let probe = LoopProbe()
        player.delegate = probe
        player.prepareToPlay()
        try await waitUntil { player.isReadyToPlay }
        #expect(player.player.actionAtItemEnd == .advance)
        player.play()
        try await waitUntil { probe.count >= 2 }
        #expect(player.playbackState == .playing)
    }

    @Test func unmutedVolumeScalesEverySupportedPCMFormat() throws {
        try checkGain(.pcmFormatFloat32, sample: Float(-0.5), quarter: -0.125)
        try checkGain(.pcmFormatFloat64, sample: Double(0.75), quarter: 0.1875)
        try checkGain(.pcmFormatInt16, sample: Int16.min, quarter: -8192)
        try checkGain(.pcmFormatInt32, sample: Int32.max, quarter: 536870911)
    }

    private func checkGain<T: Numeric>(_ type: AVAudioCommonFormat, sample: T, quarter: T) throws {
        let format = try #require(AVAudioFormat(commonFormat: type, sampleRate: 48_000, channels: 1, interleaved: false))
        let player = audioUnit()
        let source = AudioSource()
        player.renderSource = source
        player.prepare(audioFormat: format)
        #expect(!player.isMuted)
        for (gain, expected): (Float, T) in [(1, sample), (0, 0), (0.25, quarter), (-1, 0), (2, sample)] {
            player.volume = gain
            source.frames = [frame(format, [sample, sample])]
            #expect(render(player, count: 2, initial: sample) == [expected, expected])
        }
    }

    @Test func underrunReportsOnlyTheSamplesActuallyConsumed() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let player = audioUnit()
        player.prepare(audioFormat: format)
        let source = AudioSource()
        let short = frame(format, [Float(1), 2, 3])
        short.timestamp = 100
        short.duration = 3
        short.position = 42
        short.timebase = Timebase(num: 1, den: 48_000)
        source.frames = [short]
        player.renderSource = source
        #expect(render(player, count: 2, initial: Float(-1)) == [1, 2])
        player.audioPlayerDidRenderSample(sampleTimestamp: AudioTimeStamp())
        #expect(render(player, count: 4, initial: Float(-1)) == [3, 0, 0, 0])
        player.audioPlayerDidRenderSample(sampleTimestamp: AudioTimeStamp())
        #expect(render(player, count: 4, initial: Float(-1)) == [0, 0, 0, 0])
        player.audioPlayerDidRenderSample(sampleTimestamp: AudioTimeStamp())
        #expect(source.times == [102, 103].map { CMTime(value: $0, timescale: 48_000) })
        #expect(source.positions == [42, 42])
    }

    @Test(arguments: [false, true])
    func formatChangePreservesFirstFrameUntilFlushed(flush: Bool) async throws {
        let old = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let new = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        let player = audioUnit()
        player.prepare(audioFormat: old)
        let source = AudioSource()
        source.frames = [frame(old, [Float(1)]), frame(new, [Float(2), 3]), frame(new, [Float(4)])]
        player.renderSource = source
        #expect(render(player, count: 3, initial: Float(-1)) == [1, 0, 0])
        if flush { player.flush() }
        // Run after the format-change request enqueued by the manual callback.
        await withCheckedContinuation { done in DispatchQueue.main.async { done.resume() } }
        if flush {
            source.frames = [frame(old, [Float(5)])]
            #expect(render(player, count: 3, initial: Float(-1)) == [5, 0, 0])
        } else {
            #expect(render(player, count: 3, initial: Float(-1)) == [2, 3, 4])
        }
    }

    private func audioUnit() -> AudioUnitPlayer {
        AudioUnitPlayer { description in
            description.componentSubType = kAudioUnitSubType_GenericOutput
            return AudioComponentFindNext(nil, &description)
        }
    }

    private func frame<T>(_ format: AVAudioFormat, _ samples: [T]) -> AudioFrame {
        let frame = AudioFrame(dataSize: samples.count * MemoryLayout<T>.stride, audioFormat: format)
        frame.numberOfSamples = UInt32(samples.count)
        samples.withUnsafeBytes { bytes in
            UnsafeMutableRawPointer(frame.data[0]!).copyMemory(from: bytes.baseAddress!, byteCount: bytes.count)
        }
        return frame
    }

    private func render<T>(_ player: AudioUnitPlayer, count: Int, initial: T) -> [T] {
        var samples = Array(repeating: initial, count: count)
        samples.withUnsafeMutableBytes { bytes in
            var buffers = AudioBufferList(mNumberBuffers: 1, mBuffers: AudioBuffer(
                mNumberChannels: 1, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress
            ))
            withUnsafeMutablePointer(to: &buffers) {
                player.audioPlayerShouldInputData(ioData: UnsafeMutableAudioBufferListPointer($0), numberOfFrames: UInt32(count))
            }
        }
        return samples
    }

    private func waitUntil(_ predicate: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(30)
        while !predicate() {
            try #require(ContinuousClock.now < deadline)
            try await Task.sleep(for: .milliseconds(20))
        }
    }
}

private final class LoopProbe: MediaPlayerDelegate {
    var count = 0
    func readyToPlay(player _: some MediaPlayerProtocol) {}
    func changeLoadState(player _: some MediaPlayerProtocol) {}
    func changeBuffering(player _: some MediaPlayerProtocol, progress _: Int) {}
    func playBack(player _: some MediaPlayerProtocol, loopCount: Int) { count = loopCount }
    func finish(player _: some MediaPlayerProtocol, error _: Error?) {}
}

private final class AudioSource: OutputRenderSourceDelegate {
    var frames = [AudioFrame]()
    var times = [CMTime]()
    var positions = [Int64]()
    func getAudioOutputRender() -> AudioFrame? { frames.isEmpty ? nil : frames.removeFirst() }
    func getVideoOutputRender(force _: Bool) -> VideoVTBFrame? { nil }
    func setVideo(time _: CMTime, position _: Int64) {}
    func setAudio(time: CMTime, position: Int64) {
        times.append(time)
        positions.append(position)
    }
}
