import Foundation
import Libavcodec
import Libavformat
import Testing
@testable import KSPlayer

@MainActor
@Suite(.mediaFixture)
struct Wave35SwiftRecorderSubtitleTests {
    @Test(arguments: ["mp4", "mov", "mkv"])
    func recordsSubRipWhenContainerSupportsIt(container: String) async throws {
        let input = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + ".mkv")
        defer { try? FileManager.default.removeItem(at: input) }
        let data = try #require(Data(base64Encoded: Self.subRipFixture, options: .ignoreUnknownCharacters))
        try data.write(to: input)
        let result = try await record(input, container: container, inputCodec: AV_CODEC_ID_SUBRIP)
        if container == "mkv" {
            #expect(result.subtitleCodecs == [AV_CODEC_ID_SUBRIP])
            #expect(result.subtitlePackets == [Data("Loop test".utf8)])
        } else {
            #expect(result.subtitleCodecs.isEmpty)
            #expect(result.subtitlePackets.isEmpty)
        }
    }

    @Test(arguments: ["mp4", "mov", "mkv"])
    func recordsMovTextWhenContainerSupportsIt(container: String) async throws {
        let input = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/loop-subtitles.mp4")
        let result = try await record(input, container: container, inputCodec: AV_CODEC_ID_MOV_TEXT)
        if container == "mkv" {
            #expect(result.subtitleCodecs.isEmpty)
            #expect(result.subtitlePackets.isEmpty)
            return
        }
        #expect(result.subtitleCodecs == [AV_CODEC_ID_MOV_TEXT])
        let inputPackets = try inspect(input).subtitlePackets
        #expect(inputPackets.contains(Data([0, 9]) + Data("Loop test".utf8)))
        #expect(result.subtitlePackets == inputPackets)
    }

    private func record(_ input: URL, container: String, inputCodec: AVCodecID) async throws -> Recording {
        let output = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + "." + container)
        defer { try? FileManager.default.removeItem(at: output) }
        let options = KSOptions()
        options.hardwareDecode = false
        let item = MEPlayerItem(url: input, options: options)
        let delegate = SubtitleRecorder(output: output)
        item.delegate = delegate
        defer {
            item.shutdown()
            withExtendedLifetime(delegate) {}
        }
        item.prepareToPlay()
        let deadline = ContinuousClock.now + .seconds(30)
        while true {
            try #require(ContinuousClock.now < deadline, "Recorder did not reach EOF")
            if let subtitle = item.assetTracks.first(where: { $0.mediaType == .subtitle }), subtitle.isEnabled {
                try #require(subtitle.codecpar.pointee.codec_id == inputCodec)
                if subtitle.subtitle?.isEndOfFile == true { break }
                while item.getVideoOutputRender(force: true) != nil {}
                while item.getAudioOutputRender() != nil {}
            }
            try await Task.sleep(for: .milliseconds(5))
        }
        item.stopRecord()
        let result = try inspect(output)
        #expect(result.hasAudioPackets)
        #expect(result.hasVideoPackets)
        return result
    }

    private struct Recording {
        var subtitleCodecs: [AVCodecID] = []
        var subtitlePackets: [Data] = []
        var hasAudioPackets = false
        var hasVideoPackets = false
    }

    private func inspect(_ url: URL) throws -> Recording {
        var context: UnsafeMutablePointer<AVFormatContext>?
        defer { avformat_close_input(&context) }
        try #require(avformat_open_input(&context, url.path, nil, nil) == 0)
        let demuxer = try #require(context)
        var result = Recording()
        for i in 0 ..< Int(demuxer.pointee.nb_streams) {
            let parameters = demuxer.pointee.streams[i]!.pointee.codecpar.pointee
            if parameters.codec_type == AVMEDIA_TYPE_SUBTITLE { result.subtitleCodecs.append(parameters.codec_id) }
        }
        let packet = Packet()
        let core = try #require(packet.corePacket)
        while av_read_frame(demuxer, core) >= 0 {
            defer { av_packet_unref(core) }
            guard core.pointee.size > 0 else { continue }
            let stream = demuxer.pointee.streams[Int(core.pointee.stream_index)]!
            switch stream.pointee.codecpar.pointee.codec_type {
            case AVMEDIA_TYPE_SUBTITLE:
                result.subtitlePackets.append(Data(bytes: core.pointee.data, count: Int(core.pointee.size)))
            case AVMEDIA_TYPE_AUDIO: result.hasAudioPackets = true
            case AVMEDIA_TYPE_VIDEO: result.hasVideoPackets = true
            default: break
            }
        }
        return result
    }

    // 0.4 s of black MJPEG video and silent AAC with one SubRip cue in Matroska.
    private static let subRipFixture = """
    GkXfo6NChoEBQveBAULygQRC84EIQoKIbWF0cm9za2FCh4EEQoWBAhhTgGcBAAAAAAAE/hFNm3TAv4Q8QY/kTbuLU6uEFUmp
    ZlOsgaFNu4tTq4QWVK5rU6yBzE27jFOrhBJUw2dTrIIBxU27jFOrhBxTu2tTrIIEwewBAAAAAAAAUwAAAAAAAAAAAAAAAAAA
    AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAFUmp
    Zqa/hAfkxNIq17GDD0JATYCETGF2ZldBhExhdmZEiYhAgIAAAAAAABZUrmtA87+EHojnPa4BAAAAAAAAUNeBAXPFiAAAAAAA
    AAABnIEAIrWcg3VuZIiBAIaHVl9NSlBFR4OBASPjg4QL68IA4JCwgRC6gRCagQJVsIRVuYECVe6BAOwBAAAAAAAAAgAArgEA
    AAAAAABT14ECc8WIAAAAAAAAAAKcgQAitZyDdW5kiIEAhoVBX0FBQ1aqhAehIACDgQIj44OEB6EgAOGRn4EBtYhAv0AAAAAA
    AGJkgSBV7oEAY6KFFYhW5QCuAQAAAAAAAC/XgQNzxYgAAAAAAAAAA5yBACK1nIN1bmSIgQCGi1NfVEVYVC9VVEY4g4ERVe6B
    ABJUw2dA77+EmT1T9HNzzGPAi2PFiAAAAAAAAAABZ8iXRaOHRU5DT0RFUkSHikxhdmMgbWpwZWdnyKFFo4hEVVJBVElPTkSH
    kzAwOjAwOjAwLjQwMDAwMDAwMABzc8pjwItjxYgAAAAAAAAAAmfIlUWjh0VOQ09ERVJEh4hMYXZjIGFhY2fIoUWjiERVUkFU
    SU9ORIeTMDA6MDA6MDAuNTI4MDAwMDAwAHNzymPAi2PFiAAAAAAAAAADZ8iVRaOHRU5DT0RFUkSHiExhdmMgc3J0Z8ihRaOI
    RFVSQVRJT05Eh5MwMDowMDowMC4yMDAwMDAwMDAAH0O2dUIBv4TpoD9S54EAo4iCAACAAAAgB6NA0IEAAID/2P/gABBKRklG
    AAECAAABAAEAAP/bAEMACAQEBAQEBQUFBQUFBgYGBgYGBgYGBgYGBgcHBwgICAcHBwYGBwcICAgICQkJCAgICAkJCgoKDAwL
    Cw4ODhERFP/EAEsAAQEAAAAAAAAAAAAAAAAAAAAIAQEAAAAAAAAAAAAAAAAAAAAAEAEAAAAAAAAAAAAAAAAAAAAAEQEAAAAA
    AAAAAAAAAAAAAAAA/8AAEQgAEAAQAwEiAAIRAAMRAP/aAAwDAQACEQMRAD8An8AH/9mjiIIAgIAAACAHoJKhjYMAAABMb29w
    IHRlc3SbgcijiIIBAIAAACAHo0DQgQDIgP/Y/+AAEEpGSUYAAQIAAAEAAQAA/9sAQwAIBAQEBAQFBQUFBQUGBgYGBgYGBgYG
    BgYGBwcHCAgIBwcHBgYHBwgICAgJCQkICAgICQkKCgoMDAsLDg4OEREU/8QASwABAQAAAAAAAAAAAAAAAAAAAAgBAQAAAAAA
    AAAAAAAAAAAAAAAQAQAAAAAAAAAAAAAAAAAAAAARAQAAAAAAAAAAAAAAAAAAAAD/wAARCAAQABADASIAAhEAAxEA/9oADAMB
    AAIRAxEAPwCfwAf/2aOIggGAgAAAIAeglKGIggIAAAAAIAebgRB1ooQGrPwAHFO7a7i/hGFkWQe7nrOBALeK94EB8YICuvCB
    E7eN94ED8YICuvCB8LKByLuQs4HIt4v3gQHxggK68IIBDg==
    """
}

private final class SubtitleRecorder: MEPlayerDelegate {
    let output: URL

    init(output: URL) { self.output = output }

    func sourceDidOpened(_ item: MEPlayerItem) {
        item.assetTracks.first { $0.mediaType == .subtitle }?.isEnabled = true
        item.startRecord(url: output)
    }

    func sourceDidChange(_: MEPlayerItem, loadingState _: LoadingState) {}
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { Issue.record("Demux failed: \(error)") }
    func sourceDidFinished(_: MEPlayerItem) {}
    func sourceDidChange(oldBitRate _: Int64, newBitrate _: Int64) {}
}
