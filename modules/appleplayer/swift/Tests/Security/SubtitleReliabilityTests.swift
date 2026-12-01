import AppKit
import Foundation
import Libavformat
import Libavutil
import Testing
@testable import KSPlayer

struct SubtitleReliabilityTests {
    @Test func subtitleRectanglesAndASSHeadersAreBounded() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_SUBRIP
        let track = try #require(FFmpegAssetTrack(codecpar: parameters))
        let decoder = SubtitleDecode(assetTrack: track, options: KSOptions())
        var subtitle = AVSubtitle()
        subtitle.num_rects = 257
        #expect(decoder.text(subtitle: subtitle).isEmpty)
        SubtitleDecode.freeSubtitle(&subtitle)
        #expect(subtitle.num_rects == 0)

        var character = Array("a".utf8CString)
        subtitle.num_rects = 257
        character.withUnsafeMutableBufferPointer { bytes in
            var rectangle = AVSubtitleRect()
            rectangle.text = bytes.baseAddress
            withUnsafeMutablePointer(to: &rectangle) { pointer in
                var rects = Array<UnsafeMutablePointer<AVSubtitleRect>?>(repeating: pointer, count: 257)
                rects.withUnsafeMutableBufferPointer { buffer in
                    subtitle.rects = buffer.baseAddress
                    #expect(decoder.text(subtitle: subtitle).first?.text?.string == String(repeating: "a", count: 256))
                }
            }
        }

        var ownedSubtitle = AVSubtitle()
        let array = try #require(av_calloc(2, MemoryLayout<UnsafeMutablePointer<AVSubtitleRect>?>.stride))
        ownedSubtitle.rects = array.bindMemory(to: UnsafeMutablePointer<AVSubtitleRect>?.self, capacity: 2)
        ownedSubtitle.num_rects = 2
        defer { SubtitleDecode.freeSubtitle(&ownedSubtitle) }
        let rect = try #require(av_mallocz(MemoryLayout<AVSubtitleRect>.stride))
        ownedSubtitle.rects[1] = rect.bindMemory(to: AVSubtitleRect.self, capacity: 1)
        SubtitleDecode.freeSubtitle(&ownedSubtitle)
        #expect(ownedSubtitle.rects == nil)

        let limit = 1 << 20
        var context = AVCodecContext()
        context.subtitle_header_size = 32
        #expect(context.parseASSEvents() == 10)
        let header = Array("[Events]\nFormat: Layer, Start, End, Text\n".utf8)
        var storage = header + Array(repeating: UInt8(32), count: limit + 1 - header.count)
        storage.withUnsafeMutableBufferPointer { bytes in
            context.subtitle_header = bytes.baseAddress
            context.subtitle_header_size = 0
            #expect(context.parseASSEvents() == 10)
            context.subtitle_header_size = Int32(limit)
            #expect(context.parseASSEvents() == 4)
            context.subtitle_header_size = Int32(limit + 1)
            #expect(context.parseASSEvents() == 10)
        }
    }

    @Test func assFontSizesAndAnglesAreSafeForNativeFonts() throws {
        let base = ["Fontname": "Helvetica", "Fontsize": "20"].parseASSStyle()
        let baseFont = try #require(base.attrs[.font] as? NSFont)
        for size in ["NaN", "Inf", "-Inf", "-100", "0"] {
            #expect(["Fontname": "Helvetica", "Fontsize": size].parseASSStyle().attrs[.font] == nil)
            var position = base.textPosition
            let inline = "{\\fs\(size)}text".build(textPosition: &position, attributed: base.attrs)
            #expect((inline.attribute(.font, at: 0, effectiveRange: nil) as? NSFont)?.pointSize == 20)
        }
        for (size, expected): (String, CGFloat) in [("1e9", 256), ("0.1", 6), ("18", 18)] {
            let style = ["Fontname": "Helvetica", "Fontsize": size].parseASSStyle()
            #expect((style.attrs[.font] as? NSFont)?.pointSize == expected)
            var position = base.textPosition
            let inline = "{\\fs\(size)}text".build(textPosition: &position, attributed: base.attrs)
            #expect((inline.attribute(.font, at: 0, effectiveRange: nil) as? NSFont)?.pointSize == expected)
        }
        for angle in ["NaN", "Inf", "-Inf"] {
            let style = ["Fontname": "Helvetica", "Fontsize": "20", "Angle": angle].parseASSStyle()
            #expect((style.attrs[.font] as? NSFont)?.fontDescriptor == baseFont.fontDescriptor)
        }
        let rotated = ["Fontname": "Helvetica", "Fontsize": "20", "Angle": "9e307"].parseASSStyle()
        #expect(rotated.attrs[.font] is NSFont)
    }

    @Test func closedCaptionsFollowReorderedVideoAndOwnPaddedPacketData() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_EIA_608
        let track = try #require(FFmpegAssetTrack(codecpar: parameters))
        let source = Packet()
        let input = try #require(source.corePacket)
        input.pointee.pts = 120
        input.pointee.dts = 100
        source.assetTrack = track
        var frame = AVFrame()
        frame.best_effort_timestamp = 80
        frame.pts = 79
        var bytes: [UInt8] = [0, 4, 65, 66]
        let captions = try bytes.withUnsafeMutableBufferPointer { storage in
            var sideData = AVFrameSideData()
            sideData.data = try #require(storage.baseAddress) + 1
            sideData.size = 3
            let result = try #require(FFmpegDecode.closedCaptionsPacket(sideData: sideData, frame: frame, source: source, track: track))
            frame.best_effort_timestamp = .min
            #expect(FFmpegDecode.closedCaptionsPacket(sideData: sideData, frame: frame, source: source, track: track)?.timestamp == 79)
            frame.pts = .min
            #expect(FFmpegDecode.closedCaptionsPacket(sideData: sideData, frame: frame, source: source, track: track)?.timestamp == 120)
            storage[3] = 0
            return result
        }
        #expect(captions.timestamp == 80 && captions.isKeyFrame)
        let payload = try #require(captions.corePacket?.pointee.data)
        #expect(Array(UnsafeBufferPointer(start: payload, count: 3)) == [4, 65, 66])
        #expect(UnsafeBufferPointer(start: payload + 3, count: Int(AV_INPUT_BUFFER_PADDING_SIZE)).allSatisfy { $0 == 0 })
    }

    @Test func truncatedASSStylePreservesAvailableFields() throws {
        let source = """
        [Script Info]
        PlayResX: 640
        PlayResY: 360
        [V4+ Styles]
        Format: Name, MarginL, Alignment, Fontname, Fontsize
        Style:
        Style: Default,25,7
        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: 0,0:00:01.000,0:00:02.000,Default,,0,0,0,,First, second
        """
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(source.utf8))
        let part = try #require(subtitle.parts.first)
        #expect(part.text?.string == "First, second")
        #expect(part.textPosition?.leftMargin == 25)
        #expect(part.textPosition?.verticalAlign == .top)
    }

    @Test(arguments: ["[Script Info]", "[Script Info]\r\nPlayResX: 640\r\n[V4+ Styles]\r\n  "])
    func assHeaderWithoutFormatTerminates(_ source: String) throws {
        let recognized = try completeWithinDeadline {
            AssParse().canParse(scanner: Scanner(string: source))
        }
        #expect(!recognized)
    }

    @Test func assTruncatedDialogueCannotConsumeNextCue() {
        let scanner = Scanner(string: """
        Dialogue: 0,0:00:01.000
        Dialogue: 0,0:00:02.000,0:00:03.000,Default,,0,0,0,,Valid cue
        """)
        let parts = AssParse().parse(scanner: scanner)
        #expect(parts.map { $0.text?.string } == ["Valid cue"])
        #expect(parts.map(\.start) == [2])
    }

    @Test(arguments: ["", "1\r\n"])
    func srtCuesSurviveMissingIndicesAndTrailingCredits(_ firstIndex: String) throws {
        let source = firstIndex + "00:00:01,125 --> 00:00:02,250\r\nFirst\r\nline\r\n\r\n"
            + "00:00:03,000 --> 00:00:04,000\r\nSecond\r\n\r\nTranslated by volunteers"
        let parts = try completeWithinDeadline {
            let subtitle = KSSubtitle()
            try subtitle.parse(data: Data(source.utf8))
            return subtitle.parts
        }
        #expect(parts.map { $0.text?.string } == ["First\nline", "Second"])
        #expect(parts.map(\.start) == [1.125, 3])
        #expect(parts.map(\.end) == [2.250, 4])
    }

    @Test func webVTTCueAndTrailingMetadataTerminate() throws {
        let source = "WEBVTT\n\ncue-id\n00:01.000 --> 00:02.000 align:start\nHello\n\nNOTE trailing metadata"
        let parts = try completeWithinDeadline {
            let subtitle = KSSubtitle()
            try subtitle.parse(data: Data(source.utf8))
            return subtitle.parts
        }
        #expect(parts.map { $0.text?.string } == ["Hello"])
        #expect(parts.map(\.start) == [1])
    }

    @Test func parserThatDoesNotAdvanceTerminates() throws {
        struct StalledParser: KSParseProtocol {
            func canParse(scanner _: Scanner) -> Bool { true }
            func parsePart(scanner _: Scanner) -> SubtitlePart? { nil }
        }
        let parts = try completeWithinDeadline {
            StalledParser().parse(scanner: Scanner(string: "unrecognized input"))
        }
        #expect(parts.isEmpty)
    }

    @Test func concurrentASSParsesKeepStylesAndEventFormatsLocal() throws {
        let mismatches = try completeWithinDeadline {
            let lock = NSLock()
            var mismatches: [Int] = []
            DispatchQueue.concurrentPerform(iterations: 256) { index in
                let position = index.isMultiple(of: 2) ? "Start, End" : "End, Start"
                let times = index.isMultiple(of: 2) ? "0:00:01.000,0:00:02.000" : "0:00:02.000,0:00:01.000"
                let source = """
                [Script Info]
                PlayResX: \(640 + index)
                PlayResY: \(360 + index)
                [V4+ Styles]
                Format: Name, MarginL
                Style: Default,\(index + 1)
                [Events]
                Format: Layer, \(position), Style, Text
                Dialogue: 0,\(times),Default,cue \(index)
                """
                let subtitle = KSSubtitle()
                do {
                    try subtitle.parse(data: Data(source.utf8))
                    if subtitle.parts.count == 1, let part = subtitle.parts.first,
                       part.text?.string == "cue \(index)", part.textPosition?.leftMargin == CGFloat(index + 1),
                       part.start == 1, part.end == 2
                    {
                        return
                    }
                } catch {}
                lock.lock()
                mismatches.append(index)
                lock.unlock()
            }
            return mismatches
        }
        #expect(mismatches.isEmpty)
    }

    @Test func subtitleQueueEvictsWithoutAConsumer() throws {
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: KSOptions())
        let queue = track.outputRenderQueue
        defer { queue.shutdown() }
        try completeWithinDeadline {
            for timestamp in 0 ..< 4096 {
                queue.push(frame(timestamp))
            }
        }
        let oldestTimestamp: Int64 = 4096 - 256
        #expect(queue.count == 256)
        #expect(queue.maxCount == 256)
        #expect(queue.peek()?.timestamp == oldestTimestamp)
        queue.push(frame(8192)) { false }
        #expect(queue.peek()?.timestamp == oldestTimestamp)
    }

    @Test func subtitleSearchClearsConsumedSlotsBeforeWraparound() throws {
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: KSOptions())
        let queue = track.outputRenderQueue
        defer { queue.shutdown() }
        try completeWithinDeadline {
            for timestamp in 0 ..< 256 {
                queue.push(frame(timestamp))
            }
        }
        #expect(queue.search { $0.timestamp == 254 }.map(\.timestamp) == [254])
        #expect(queue.count == 1)
        queue.push(frame(257))
        queue.push(frame(256))
        #expect(queue.pop()?.timestamp == 255)
        #expect(queue.pop()?.timestamp == 256)
        #expect(queue.pop()?.timestamp == 257)
    }

    @Test func immersivePlayerLookupFallsBackForMissingOrWrongClass() {
        let options = KSOptions()
        options.display = .vr
        options.firstPlayerTypeOverride = KSAVPlayer.self
        #expect(KSPlayerLayer.firstPlayerType(for: options, immersivePlayerClass: { nil }) == KSAVPlayer.self)
        #expect(KSPlayerLayer.firstPlayerType(for: options, immersivePlayerClass: { NSObject.self }) == KSAVPlayer.self)
        #expect(KSPlayerLayer.firstPlayerType(for: options, immersivePlayerClass: { KSMEPlayer.self }) == KSMEPlayer.self)
        options.firstPlayerTypeOverride = nil
        #expect(KSPlayerLayer.firstPlayerType(for: options, immersivePlayerClass: { nil }) == KSOptions.firstPlayerType)
    }

    @Test func subtitleDecoderContinuesAfterRejectedAndEmptyPackets() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_SUBRIP
        let track = try #require(FFmpegAssetTrack(codecpar: parameters))
        let decoder = SubtitleDecode(assetTrack: track, options: KSOptions())
        defer { decoder.shutdown() }

        let packet = Packet()
        packet.assetTrack = track
        let core = try #require(packet.corePacket)
        core.pointee.size = 1  // FFmpeg rejects a nonempty packet with nil data.
        decoder.decodeFrame(from: packet) { _ in Issue.record("Unexpected output from a rejected packet") }
        core.pointee.size = 0
        decoder.decodeFrame(from: packet) { _ in Issue.record("Unexpected output from an empty packet") }

        let payload = Array("decoded subtitle".utf8)
        try #require(av_new_packet(core, Int32(payload.count)) == 0)
        let data = try #require(core.pointee.data)
        try payload.withUnsafeBufferPointer { bytes in
            let start = try #require(bytes.baseAddress)
            data.update(from: start, count: bytes.count)
        }
        var cues: [String?] = []
        decoder.decodeFrame(from: packet) { result in
            cues.append((try? result.get() as? SubtitleFrame)?.part.text?.string)
        }
        #expect(cues == ["decoded subtitle"])
    }

    private func frame(_ timestamp: Int) -> SubtitleFrame {
        let frame = SubtitleFrame(part: SubtitlePart(0, 1, ""), timebase: .defaultValue)
        frame.timestamp = Int64(timestamp)
        return frame
    }

    private func completeWithinDeadline<T>(_ operation: @escaping () throws -> T) throws -> T {
        let box = SubtitleDeadlineBox<T>()
        let done = DispatchSemaphore(value: 0)
        // Run on a dedicated OS thread instead of DispatchQueue.global() so
        // concurrent Swift Testing suites cannot starve the deadline probe on
        // low-core CI runners.
        Thread.detachNewThread {
            box.result = Result(catching: operation)
            done.signal()
        }
        try #require(done.wait(timeout: .now() + 15) == .success, "Operation must finish without a consumer or further input")
        return try #require(box.result).get()
    }
}

private final class SubtitleDeadlineBox<T>: @unchecked Sendable {
    var result: Result<T, Error>?
}

extension SubtitleReliabilityTests {
    @Test func webVTTEndTimeExcludesCueSettings() throws {
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data("WEBVTT\n\n00:01.000 --> 00:02.250 align:start position:20%\nHello".utf8))
        let part = try #require(subtitle.parts.first)
        #expect(part.start == 1)
        #expect(part.end == 2.25)
    }

    @Test func webVTTSkipsHeaderAndNoteBlocksAndNonTimestampArrows() throws {
        let source = """
        WEBVTT - 00:00.100 --> 00:00.200

        NOTE
        00:00.500 --> 00:00.900
        Commented out cue

        Speaker: A --> B: C
        00:01.500 --> 00:03.250 line:80%
        Actual line
        """
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(source.utf8))
        #expect(subtitle.parts.count == 1)
        let part = try #require(subtitle.parts.first)
        #expect(part.start == 1.5)
        #expect(part.end == 3.25)
        #expect(part.text?.string == "Actual line")
    }

    @Test func srtShortCommaFractionsScaleCorrectly() throws {
        let source = """
        1
        00:00:01,5 --> 00:00:02,25
        Hello
        """
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(source.utf8))
        let part = try #require(subtitle.parts.first)
        #expect(part.start == 1.5)
        #expect(part.end == 2.25)
    }

    @Test func carriageReturnSubtitlePreservesMultilineCue() throws {
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data("WEBVTT\r\r00:01.000 --> 00:02.000\rFirst\rsecond\r\r00:03.000 --> 00:04.000\rThird".utf8))
        #expect(subtitle.parts.map { $0.text?.string } == ["First\nsecond", "Third"])
    }

    @Test func assEventsWithoutStyleTableRespectDeclaredOrder() throws {
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data("""
        [Script Info]
        ScriptType: v4.00+
        [Events]
        Format: Layer, End, Start, Style, Text
        Dialogue: 0,0:00:05.00,0:00:02.00,Default,Hello
        """.utf8))
        let part = try #require(subtitle.parts.first)
        #expect(part.start == 2 && part.end == 5)
        #expect(part.text?.string == "Hello")
    }
}
