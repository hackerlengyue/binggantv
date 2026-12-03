import Foundation
import Libavformat
import Testing
@testable import KSPlayer

private func fixture(_ name: String) -> URL {
    URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
}

func makeWave34HLSFixture(in directory: URL) throws -> URL {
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

@MainActor
@Suite(.mediaFixture)
struct Wave34SwiftFixesTests {
    @Test(arguments: [false, true])
    func adaptationRequiresAnAdaptivePresentation(hls: Bool) async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = hls ? try makeWave34HLSFixture(in: directory) : fixture("variants.mp4")
        let options = ProbeAdaptationOptions()
        options.hardwareDecode = false
        let item = MEPlayerItem(url: url, options: options)
        let gate = OpenGate()
        item.delegate = gate
        defer {
            gate.resume.signal()
            item.shutdown()
        }
        item.prepareToPlay()
        try await eventually("adaptive input opening") { gate.opened.wait(timeout: .now()) == .success }
        let videos = item.assetTracks.filter { $0.mediaType == .video }
        try #require(Set(videos.map(\.bitRate)).count == 2 && videos.allSatisfy { $0.bitRate > 0 })
        let selected = try #require(videos.first { $0.isEnabled })
        item.codecDidChangeCapacity()
        #expect(options.rates == (hls ? [100_000, 250_000] : []))
        #expect(selected.isEnabled == !hls)
        #expect(videos.filter(\.isEnabled).count == 1)
    }

    @Test(arguments: [false, true])
    func timedTextKeepsLiteralBraces(vtt: Bool) throws {
        let header = vtt ? "WEBVTT\n\n" : "1\n"
        let markup = vtt ? "<c.green>text</c>" : #"<font color="red">text</font>"#
        let cue = header + """
        00:00:01.000 --> 00:00:02.000
        Use {left} or {right}.
        <i>Use {left}</i> <u>or</u> <b>{right}</b> \(markup) <unknown>
        unmatched {brace
        """
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(cue.utf8))
        #expect(subtitle.parts.first?.text?.string == "Use {left} or {right}.\nUse {left} or {right} text <unknown>\nunmatched {brace")
    }

    @Test func assStillAppliesOverrideBlocks() throws {
        let cue = #"""
        [Script Info]
        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\an8\i1}top
        """#
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(cue.utf8))
        let part = try #require(subtitle.parts.first)
        #expect(part.text?.string == "top")
        #expect(part.textPosition?.verticalAlign == .top)
        #expect(part.text?.attribute(.obliqueness, at: 0, effectiveRange: nil) as? Double == 1)
    }

    @Test func recorderUsesSelectedCodecAndPackets() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let input = directory.appendingPathComponent("input.mkv")
        let output = directory.appendingPathComponent("recording.mkv")
        try makeTwoAudioTracks(at: input)
        let options = SecondAudioOptions()
        options.outputURL = output
        let item = MEPlayerItem(url: input, options: options)
        defer { item.shutdown() }
        item.prepareToPlay()
        let deadline = ContinuousClock.now + .seconds(30)
        while item.getAudioOutputRender() == nil {
            try #require(ContinuousClock.now < deadline)
            try await Task.sleep(for: .milliseconds(10))
        }
        item.stopRecord()
        #expect(item.assetTracks.filter(\.isEnabled).map(\.trackID) == [1])

        var demuxer: UnsafeMutablePointer<AVFormatContext>?
        defer { avformat_close_input(&demuxer) }
        try #require(avformat_open_input(&demuxer, output.path, nil, nil) == 0)
        let context = try #require(demuxer)
        try #require(context.pointee.nb_streams == 1)
        let parameters = try #require(context.pointee.streams[0]?.pointee.codecpar).pointee
        #expect(parameters.codec_id == AV_CODEC_ID_PCM_S16LE)
        #expect(parameters.sample_rate == 16000)
        #expect(parameters.ch_layout.nb_channels == 2)
        let packet = Packet()
        let core = try #require(packet.corePacket)
        var bytes = Data()
        while av_read_frame(context, core) >= 0 {
            #expect(core.pointee.stream_index == 0)
            bytes.append(core.pointee.data, count: Int(core.pointee.size))
            av_packet_unref(core)
        }
        #expect(bytes == Data(repeating: 0x42, count: 4096))
    }

    private func makeTwoAudioTracks(at url: URL) throws {
        var output: UnsafeMutablePointer<AVFormatContext>?
        try #require(avformat_alloc_output_context2(&output, nil, nil, url.path) >= 0)
        let context = try #require(output)
        defer { avformat_free_context(context) }
        for i in 0 ..< 2 {
            let stream = try #require(avformat_new_stream(context, nil))
            let parameters = try #require(stream.pointee.codecpar)
            parameters.pointee.codec_type = AVMEDIA_TYPE_AUDIO
            parameters.pointee.codec_id = i == 0 ? AV_CODEC_ID_PCM_U8 : AV_CODEC_ID_PCM_S16LE
            parameters.pointee.sample_rate = i == 0 ? 8000 : 16000
            parameters.pointee.bits_per_coded_sample = i == 0 ? 8 : 16
            av_channel_layout_default(&parameters.pointee.ch_layout, Int32(i + 1))
            stream.pointee.time_base = AVRational(num: 1, den: parameters.pointee.sample_rate)
        }
        try #require(avio_open(&context.pointee.pb, url.path, AVIO_FLAG_WRITE) == 0)
        defer { avio_closep(&context.pointee.pb) }
        try #require(avformat_write_header(context, nil) == 0)
        for i in 0 ..< 2 {
            let packet = Packet()
            let core = try #require(packet.corePacket)
            let size = i == 0 ? 512 : 4096
            try #require(av_new_packet(core, Int32(size)) == 0)
            memset(core.pointee.data, i == 0 ? 0x31 : 0x42, size)
            core.pointee.stream_index = Int32(i)
            core.pointee.pts = 0
            core.pointee.dts = 0
            core.pointee.duration = 64 // Matroska time base is milliseconds.
            try #require(av_interleaved_write_frame(context, core) == 0)
        }
        try #require(av_write_trailer(context) == 0)
    }
}

private final class SecondAudioOptions: KSOptions {
    override func wantedAudio(tracks _: [MediaPlayerTrack]) -> Int? { 1 }
}

private final class ProbeAdaptationOptions: KSOptions {
    var rates = [Int64]()

    override func adaptable(state: VideoAdaptationState?) -> (Int64, Int64)? {
        guard let state, let current = state.bitRateStates.last?.bitRate else { return nil }
        rates = state.bitRates
        return rates.first { $0 != current }.map { (current, $0) }
    }
}

private final class OpenGate: MEPlayerDelegate {
    let opened = DispatchSemaphore(value: 0)
    let resume = DispatchSemaphore(value: 0)
    func sourceDidOpened(_: MEPlayerItem) {
        opened.signal()
        _ = resume.wait(timeout: .now() + 30)
    }
    func sourceDidChange(_: MEPlayerItem, loadingState _: LoadingState) {}
    func sourceDidFailed(_: MEPlayerItem, error _: NSError) {}
    func sourceDidFinished(_: MEPlayerItem) {}
    func sourceDidChange(oldBitRate _: Int64, newBitrate _: Int64) {}
}
