import AppKit
import CoreMedia
import Foundation
import Libavformat
import Libavutil
import SwiftUI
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

    @Test(arguments: [Int32(100), 25])
    func accurateSeekKeepsAShortCueOnCoarseTimebases(timebaseDen: Int32) throws {
        let (assetTrack, track) = try makeCoarseSubtitleTrack(timebaseDen: timebaseDen)
        defer { track.shutdown() }
        track.decode()
        // The cue ends at 1,001 ms. Rescaling that end into the frame's time
        // base truncates it to 100 ticks (1/100) or 25 ticks (1/25), so a
        // filter that compares `timestamp + duration` against the target sees
        // 1.0 s and drops a cue still on screen at 1.0005 s.
        let frame = SubtitleFrame(
            part: SubtitlePart(0, 1.001, "boundary"),
            timebase: Timebase(num: 1, den: timebaseDen)
        )
        frame.timestamp = 0
        frame.duration = av_rescale_q(1001, AVRational(num: 1, den: 1000), frame.timebase.rational)
        track.decoderMap[assetTrack.trackID] = SyntheticSubtitleDecoder(frame: frame)
        track.seek(time: 1.0005)
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 0, duration: 0, text: "boundary"))

        let output = try #require(
            track.getOutputRender(),
            "A cue ending at 1,001 ms must survive a 1.0005 s seek on a 1/\(timebaseDen) time base"
        )
        #expect(output === frame)
    }

    @Test(arguments: [Int32(100), 25])
    func accurateSeekDropsACueEndingBeforeTheTargetOnCoarseTimebases(timebaseDen: Int32) throws {
        let (assetTrack, track) = try makeCoarseSubtitleTrack(timebaseDen: timebaseDen)
        defer { track.shutdown() }
        track.decode()
        // Ends at exactly 1,000 ms: before the 1.0005 s target, so the exact
        // end comparison must still drop it.
        let frame = SubtitleFrame(
            part: SubtitlePart(0, 1.0, "expired"),
            timebase: Timebase(num: 1, den: timebaseDen)
        )
        frame.timestamp = 0
        frame.duration = av_rescale_q(1000, AVRational(num: 1, den: 1000), frame.timebase.rational)
        track.decoderMap[assetTrack.trackID] = SyntheticSubtitleDecoder(frame: frame)
        track.seek(time: 1.0005)
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 0, duration: 0, text: "expired"))

        #expect(track.outputRenderQueue.count == 0, "A cue ending at 1,000 ms must be dropped by a 1.0005 s seek")
    }

    private func makeCoarseSubtitleTrack(timebaseDen: Int32) throws -> (FFmpegAssetTrack, SyncPlayerItemTrack<SubtitleFrame>) {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_SUBRIP
        let assetTrack = try #require(FFmpegAssetTrack(codecpar: parameters))
        assetTrack.timebase = Timebase(num: 1, den: timebaseDen)
        let options = KSOptions()
        options.isAccurateSeek = true
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        return (assetTrack, track)
    }

    @Test func outOfOrderSubtitleCannotResurrectASupersededOpenEndedCue() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_SUBRIP
        let assetTrack = try #require(FFmpegAssetTrack(codecpar: parameters))
        assetTrack.timebase = Timebase(num: 1, den: 1000)
        let options = KSOptions()
        options.isAccurateSeek = true
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        defer { track.shutdown() }
        track.decode()
        track.seek(time: 10.0)

        // The expired replacement at 5.0 decodes first. The accurate-seek
        // filter discards it, but it still superseded every open-ended cue
        // that began before 5.0.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 5.0, duration: 1.0, text: "replacement"))
        #expect(track.outputRenderQueue.count == 0)

        // The older open-ended cue decodes afterwards and must not be revived
        // at the 10.0 s seek target.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 2.0, duration: 0, text: "stale open"))
        #expect(track.outputRenderQueue.count == 0, "An out-of-order open-ended cue must not outlive its replacement")

        // Even after a future finite cue at 12.0 s clears `_seekTime`, a late
        // open-ended cue from before 5.0 s must still be rejected by the epoch
        // watermark rather than reappearing at 10.0 s.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 12.0, duration: 1.0, text: "future cue"))
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 2.0, duration: 0, text: "late stale open"))
        let visibleAt10 = track.outputRenderQueue.search { $0.part == 10.0 }
        #expect(visibleAt10.isEmpty, "Superseded open-ended cue reappeared after a future finite cue cleared _seekTime")
        let visibleAt12 = track.outputRenderQueue.search { $0.part == 12.5 }
        #expect(visibleAt12.count == 1 && visibleAt12[0].part.text?.string == "future cue")

        // A backward seek starts a new epoch: use an open-ended cue at 2.0 s
        // (strictly below the old 5.0 s watermark) so a leaked watermark would
        // drop it and fail this assertion.
        track.seek(time: 2.5)
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 2.0, duration: 0, text: "open after backward seek"))
        let frame = try #require(track.getOutputRender())
        #expect(frame.part.text?.string == "open after backward seek")

        // Simultaneous cues at the same timestamp are a dual-line subtitle,
        // not a replacement: neither supersedes the other.
        track.seek(time: 22.0)
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 21.0, duration: 0, text: "line one"))
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 21.0, duration: 0, text: "line two"))
        let visible = track.outputRenderQueue.search { $0.part == 21.0 }
        #expect(visible.count == 2, "Same-timestamp cues must not supersede each other")
    }

    @Test(arguments: [0.0, 100.0])
    func accurateSeekKeepsActiveAndOpenEndedEmbeddedSubtitles(containerStart: TimeInterval) throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_SUBRIP
        let assetTrack = try #require(FFmpegAssetTrack(codecpar: parameters))
        assetTrack.timebase = Timebase(num: 1, den: 1000)
        assetTrack.startTime = CMTime(value: Int64((containerStart * 1000).rounded()), timescale: 1000)
        let options = KSOptions()
        options.isAccurateSeek = true
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        defer { track.shutdown() }
        track.decode()
        track.seek(time: containerStart + 0.5)

        // Ends before the seek target: discarded.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: containerStart + 0.1, duration: 0.2, text: "expired"))
        #expect(track.outputRenderQueue.count == 0)

        // No duration in the container: open ended and still on screen.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: containerStart + 0.2, duration: 0, text: "open"))
        let openFrame = try #require(track.getOutputRender())
        #expect(openFrame.part.end == .infinity)
        #expect(openFrame.duration == 0)

        // Spans the seek target: kept, with a frame duration that covers the
        // whole cue so the seek filter can tell it is still active.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: containerStart + 0.1, duration: 0.8, text: "active"))
        let activeFrame = try #require(track.getOutputRender())
        #expect(activeFrame.duration == 800)
        // Cue times are presented relative to the container start, while the
        // seek filter compares absolute frame timestamps.
        #expect(abs(activeFrame.part.start - 0.1) < 0.001)
        #expect(abs(activeFrame.part.end - 0.9) < 0.001)
        // `frame.seconds` is the packet's absolute start; the frame duration
        // carries the cue's end for the seek filter.
        #expect(activeFrame.seconds + Double(activeFrame.duration) / 1000 >= containerStart + 0.9 - 0.001)
    }

    @Test func accurateSeekKeepsACueEndingOneTickPastTheTarget() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_SUBRIP
        let assetTrack = try #require(FFmpegAssetTrack(codecpar: parameters))
        assetTrack.timebase = Timebase(num: 1, den: 1000)
        // Start well past zero: a raw timestamp of 100,000 ticks cannot hide a
        // milliseconds-to-ticks rounding error behind a zero timestamp.
        assetTrack.startTime = CMTime(value: 100_000, timescale: 1000)
        let options = KSOptions()
        options.isAccurateSeek = true
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        defer { track.shutdown() }
        track.decode()
        // The 1,001-tick cue ends half a tick after the seek target. Rounding
        // the duration through `Double` seconds truncated it to 1,000 ticks,
        // which made the accurate-seek filter drop a cue still on screen.
        track.seek(time: 100.0 + 1.0005)
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 100, duration: 1.001, text: "boundary"))

        let frame = try #require(track.getOutputRender(), "A cue ending past the seek target must survive")
        #expect(frame.timestamp == 100_000)
        #expect(frame.duration == 1001)
        #expect(frame.part.text?.string == "boundary")
        #expect(abs(frame.part.end - 1.001) < 0.000_5)
    }

    @Test(arguments: ["none", "finite", "open-ended"])
    func accurateSeekRetiresOnlyASupersededOpenEndedCue(supersedingCue: String) throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_SUBRIP
        let assetTrack = try #require(FFmpegAssetTrack(codecpar: parameters))
        assetTrack.timebase = Timebase(num: 1, den: 1000)
        let options = KSOptions()
        options.isAccurateSeek = true
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        defer { track.shutdown() }
        track.decode()
        track.seek(time: 0.5)

        // The post-seek demuxer replays the cue that was on screen before the
        // target. It never ended on its own, so the accurate-seek filter keeps
        // it visible past the target.
        track.putPacket(packet: try subtitlePacket(assetTrack, at: 0.1, duration: 0, text: "open"))
        #expect(track.outputRenderQueue.peek()?.part.text?.string == "open")

        switch supersedingCue {
        case "finite":
            // Ends at 0.45s, before the 0.5s target: the filter discards the
            // frame, and the open-ended cue it cleared must be retired with it.
            track.putPacket(packet: try subtitlePacket(assetTrack, at: 0.3, duration: 0.15, text: "replacement"))
        case "open-ended":
            track.putPacket(packet: try subtitlePacket(assetTrack, at: 0.3, duration: 0, text: "replacement"))
        default:
            break
        }

        // Emulates EmbeddedSubtitleView (Appleplayer.swift:127): the view asks
        // the track for every queued cue containing the playback time.
        let visible = track.outputRenderQueue.search { $0.part == 0.5 }
            .compactMap { $0.part.text?.string }
        switch supersedingCue {
        case "finite":
            #expect(visible.isEmpty, "An expired replacement must not leave the cleared cue visible")
        case "open-ended":
            #expect(visible == ["replacement"], "An open-ended replacement must replace the old cue")
        default:
            #expect(visible == ["open"], "An uncleared open-ended cue stays visible past the target")
        }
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

/// Emits one crafted cue for every packet, so a test can control the cue's
/// exact end time independently of the track's time base.
private final class SyntheticSubtitleDecoder: DecodeProtocol {
    let frame: SubtitleFrame

    init(frame: SubtitleFrame) {
        self.frame = frame
    }

    func decode() {}

    func decodeFrame(from _: Packet, completionHandler: @escaping (Result<MEFrame, Error>) -> Void) {
        completionHandler(.success(frame))
    }

    func doFlushCodec() {}

    func shutdown() {}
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

    @Test func assCommentAndNonDialogueEventsNeverBecomeVisibleCues() throws {
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data("""
        [Script Info]
        ScriptType: v4.00+
        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Comment: 0,0:00:01.00,0:00:05.00,Default,,0,0,0,,Hidden note
        Picture: 0,0:00:00.00,0:00:00.00,Default,,0,0,0,,image.png
        Sound: 0,0:00:00.00,0:00:00.00,Default,,0,0,0,,sound.wav
        Dialogue: 0,0:00:02.00,0:00:03.00,Default,,0,0,0,,Visible
        """.utf8))
        #expect(subtitle.parts.map { $0.text?.string } == ["Visible"])
        #expect(subtitle.parts.map(\.start) == [2])
    }

    @Test func assInlineBoldUsesFontWeightAndSurvivesParentTags() throws {
        let base = try #require(NSFont(name: "Helvetica", size: 20))
        var position = TextPosition()
        let text = "{\\b1}A{\\bord2\\blur2}B".build(textPosition: &position, attributed: [.font: base])
        let first = text.attributes(at: 0, effectiveRange: nil)
        // Bold is a weight, not a horizontal expansion.
        #expect(first[.expansion] == nil)
        #expect((first[.font] as? NSFont)?.fontDescriptor.symbolicTraits.contains(.bold) == true)
        // `\bord` and `\blur` are not `\b`: B must stay bold.
        let second = text.attributes(at: text.length - 1, effectiveRange: nil)
        #expect((second[.font] as? NSFont)?.fontDescriptor.symbolicTraits.contains(.bold) == true)
    }

    @Test func assAdjacentOverrideBlocksAndFullTagNamesKeepEarlierStyles() throws {
        let base = try #require(NSFont(name: "Helvetica", size: 20))
        var position = TextPosition()
        let adjacent = "{\\b1}{\\i1}both".build(textPosition: &position, attributed: [.font: base])
        let attributes = adjacent.attributes(at: 0, effectiveRange: nil)
        #expect((attributes[.font] as? NSFont)?.fontDescriptor.symbolicTraits.contains(.bold) == true)
        #expect((attributes[.obliqueness] as? NSNumber)?.doubleValue == 1)

        // `\clip(...)` used to be read as `\c` and cleared the colour.
        var clipPosition = TextPosition()
        let clip = "{\\c&H0000FF&}red{\\clip(0,0,10,10)}kept"
            .build(textPosition: &clipPosition)
        let red = clip.attributes(at: 0, effectiveRange: nil)
        let kept = clip.attributes(at: clip.length - 1, effectiveRange: nil)
        #expect(red[.foregroundColor] != nil)
        #expect((kept[.foregroundColor] as? NSColor) == (red[.foregroundColor] as? NSColor))
    }

    @Test func assFontNameAloneChangesTheFace() throws {
        let base = try #require(NSFont(name: "Helvetica", size: 20))
        var position = TextPosition()
        let text = "{\\fnCourier}text".build(textPosition: &position, attributed: [.font: base])
        let font = try #require(text.attribute(.font, at: 0, effectiveRange: nil) as? NSFont)
        #expect(font.fontName.contains("Courier"))
        #expect(font.pointSize == 20)
    }

    @Test func assFontNamePreservesInheritedBoldUntilCleared() throws {
        let base = try #require(NSFont(name: "Courier", size: 20))
        var position = TextPosition()
        let text = "{\\b1}A{\\fnHelvetica}B{\\b0}C".build(textPosition: &position, attributed: [.font: base])
        #expect(text.string == "ABC")
        let fontA = try #require(text.attribute(.font, at: 0, effectiveRange: nil) as? NSFont)
        let fontB = try #require(text.attribute(.font, at: 1, effectiveRange: nil) as? NSFont)
        let fontC = try #require(text.attribute(.font, at: 2, effectiveRange: nil) as? NSFont)
        #expect(fontA.fontDescriptor.symbolicTraits.contains(.bold))
        #expect(fontB.fontName.contains("Helvetica"))
        #expect(fontB.fontDescriptor.symbolicTraits.contains(.bold))
        #expect(fontC.fontName.contains("Helvetica"))
        #expect(!fontC.fontDescriptor.symbolicTraits.contains(.bold))

        // Style-level bold must also survive an inline `\fn` face change.
        let boldStyle = ["Fontname": "Courier", "Fontsize": "18", "Bold": "1"].parseASSStyle()
        var stylePosition = TextPosition()
        let styled = "A{\\fnHelvetica}B{\\b0}C".build(textPosition: &stylePosition, attributed: boldStyle.attrs)
        let styledB = try #require(styled.attribute(.font, at: 1, effectiveRange: nil) as? NSFont)
        let styledC = try #require(styled.attribute(.font, at: 2, effectiveRange: nil) as? NSFont)
        #expect(styledB.fontName.contains("Helvetica"))
        #expect(styledB.fontDescriptor.symbolicTraits.contains(.bold))
        #expect(!styledC.fontDescriptor.symbolicTraits.contains(.bold))
    }

    @Test func bitmapSubtitleDecodePreservesRectAndCanvasSize() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_DVD_SUBTITLE
        parameters.width = 1920
        parameters.height = 1080
        let track = try #require(FFmpegAssetTrack(codecpar: parameters))
        let decoder = SubtitleDecode(assetTrack: track, options: KSOptions())
        defer { decoder.shutdown() }

        var pixels = Array<UInt8>(repeating: 1, count: 16 * 8)
        var palette = Array<UInt32>(repeating: 0, count: 256)
        palette[1] = 0xFFFF_FFFF

        let singlePart = try pixels.withUnsafeMutableBufferPointer { pixelBuf in
            try palette.withUnsafeMutableBytes { paletteBuf -> SubtitlePart in
                var rect = AVSubtitleRect()
                rect.type = SUBTITLE_BITMAP
                rect.x = 96
                rect.y = 54
                rect.w = 16
                rect.h = 8
                rect.nb_colors = 2
                rect.data.0 = pixelBuf.baseAddress
                rect.data.1 = paletteBuf.baseAddress?.assumingMemoryBound(to: UInt8.self)
                rect.linesize.0 = 16
                var subtitle = AVSubtitle()
                subtitle.num_rects = 1
                return try withUnsafeMutablePointer(to: &rect) { rectPtr in
                    var rects: [UnsafeMutablePointer<AVSubtitleRect>?] = [rectPtr]
                    return try rects.withUnsafeMutableBufferPointer { rectsBuf in
                        subtitle.rects = rectsBuf.baseAddress
                        let parts = decoder.text(subtitle: subtitle)
                        return try #require(parts.first)
                    }
                }
            }
        }
        #expect(singlePart.image != nil)
        #expect(singlePart.origin == CGPoint(x: 96, y: 54))
        #expect(singlePart.imageRect == CGRect(x: 96, y: 54, width: 16, height: 8))
        #expect(singlePart.canvasSize == CGSize(width: 1920, height: 1080))

        // Multi-rect bitmap cues composite into a canvas-aligned rect from (0, 0) to max extents.
        let multiPart = try pixels.withUnsafeMutableBufferPointer { pixelBuf in
            try palette.withUnsafeMutableBytes { paletteBuf -> SubtitlePart in
                var topRect = AVSubtitleRect()
                topRect.type = SUBTITLE_BITMAP
                topRect.x = 100
                topRect.y = 40
                topRect.w = 16
                topRect.h = 8
                topRect.nb_colors = 2
                topRect.data.0 = pixelBuf.baseAddress
                topRect.data.1 = paletteBuf.baseAddress?.assumingMemoryBound(to: UInt8.self)
                topRect.linesize.0 = 16

                var bottomRect = topRect
                bottomRect.x = 300
                bottomRect.y = 900

                var subtitle = AVSubtitle()
                subtitle.num_rects = 2
                return try withUnsafeMutablePointer(to: &topRect) { topPtr in
                    try withUnsafeMutablePointer(to: &bottomRect) { bottomPtr in
                        var rects: [UnsafeMutablePointer<AVSubtitleRect>?] = [topPtr, bottomPtr]
                        return try rects.withUnsafeMutableBufferPointer { rectsBuf in
                            subtitle.rects = rectsBuf.baseAddress
                            let parts = decoder.text(subtitle: subtitle)
                            return try #require(parts.first)
                        }
                    }
                }
            }
        }
        #expect(multiPart.image != nil)
        #expect(multiPart.origin == .zero)
        #expect(multiPart.imageRect == CGRect(x: 0, y: 0, width: 316, height: 908))
        #expect(multiPart.canvasSize == CGSize(width: 1920, height: 1080))
    }

    @Test func hlsTimelineSubtitleOffsetTracksDiscontinuityEpochsAndTrailingCues() {
        let origin = CMTime(seconds: 1.4, preferredTimescale: 90_000)
        var timeline = HLSPresentationTimeline(
            discontinuities: [CMTime(seconds: 7.0, preferredTimescale: 90_000)],
            playlistOrigin: origin
        )
        let step = CMTime(seconds: 0.1, preferredTimescale: 90_000)
        let videoStream: Int32 = 0
        let audioStream: Int32 = 1
        let subtitleStream: Int32 = 2

        // Segment 1 (raw 1.4 .. 8.3s, offset 0)
        let v1 = timeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        let a1 = timeline.apply(dts: origin, duration: step, pts: origin, stream: audioStream)
        #expect(v1.offset == .zero && a1.offset == .zero)
        let s1 = timeline.applySubtitle(timestamp: CMTime(seconds: 2.4, preferredTimescale: 90_000), stream: subtitleStream)
        #expect(s1.offset == .zero && !s1.startsDiscontinuity)

        let seg1End = CMTime(seconds: 8.3, preferredTimescale: 90_000)
        _ = timeline.apply(dts: seg1End, duration: step, pts: seg1End, stream: videoStream)
        _ = timeline.apply(dts: seg1End, duration: step, pts: seg1End, stream: audioStream)

        // Video crosses #EXT-X-DISCONTINUITY first (raw resets to 1.4s -> offset +7.0s),
        // while audio still has a trailing packet on segment 1.
        let v2 = timeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        #expect(abs(v2.offset.seconds - 7.0) < 0.001 && v2.startsDiscontinuity)

        // Trailing segment 1 subtitle near 8.0s stays on the outgoing epoch.
        let trailingS1 = timeline.applySubtitle(timestamp: CMTime(seconds: 8.0, preferredTimescale: 90_000), stream: subtitleStream)
        #expect(trailingS1.offset == .zero && !trailingS1.startsDiscontinuity)

        // Audio crosses the discontinuity; both media streams are now on +7.0s.
        let a2 = timeline.apply(dts: origin, duration: step, pts: origin, stream: audioStream)
        #expect(abs(a2.offset.seconds - 7.0) < 0.001 && a2.startsDiscontinuity)

        // Segment 2 sparse subtitle (raw PTS 3.0s > segment 1's 2.4s) still transitions cleanly.
        let s2 = timeline.applySubtitle(timestamp: CMTime(seconds: 3.0, preferredTimescale: 90_000), stream: subtitleStream)
        #expect(abs(s2.offset.seconds - 7.0) < 0.001 && s2.startsDiscontinuity)

        // Subsequent segment 2 subtitle stays on +7.0s without re-triggering discontinuity.
        let s3 = timeline.applySubtitle(timestamp: CMTime(seconds: 5.0, preferredTimescale: 90_000), stream: subtitleStream)
        #expect(abs(s3.offset.seconds - 7.0) < 0.001 && !s3.startsDiscontinuity)
    }

    @Test func subtitleDecodeAppliesPresentationOffsetToTextAndBitmapCuesAcrossResetAndSeek() throws {
        // 1. Text subtitles across a timestamp reset (segment 2 raw PTS < segment 1 raw PTS)
        var textParams = AVCodecParameters()
        textParams.codec_type = AVMEDIA_TYPE_SUBTITLE
        textParams.codec_id = AV_CODEC_ID_SUBRIP
        let textAsset = try #require(FFmpegAssetTrack(codecpar: textParams))
        textAsset.timebase = Timebase(num: 1, den: 1000)
        textAsset.startTime = CMTime(value: 1400, timescale: 1000)
        let options = KSOptions()
        options.isAccurateSeek = true
        let textTrack = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        textTrack.timestampsMayDiscontinue = true
        defer { textTrack.shutdown() }
        textTrack.decode()

        // Segment 1 cue at raw 2.4s (playlist 1.0..2.0s)
        let seg1Packet = try subtitlePacket(textAsset, at: 2.4, duration: 1.0, text: "seg1 cue")
        // Segment 2 cue resets to raw 2.0s with presentationOffset +7.0s (playlist 7.6..8.6s)
        let seg2Packet = try subtitlePacket(textAsset, at: 2.0, duration: 1.0, text: "seg2 cue")
        seg2Packet.presentationOffset = CMTime(value: 7000, timescale: 1000)
        seg2Packet.startsTimestampDiscontinuity = true

        textTrack.putPacket(packet: seg1Packet)
        textTrack.putPacket(packet: seg2Packet)

        // Searching for segment 1 cue must NOT evict segment 2 cue despite smaller raw PTS.
        let firstVisible = textTrack.outputRenderQueue.search { $0.part == 1.5 }
        #expect(firstVisible.map { $0.part.text?.string } == ["seg1 cue"])
        let secondVisible = textTrack.outputRenderQueue.search { $0.part == 8.0 }
        #expect(secondVisible.map { $0.part.text?.string } == ["seg2 cue"])
        #expect(abs((secondVisible.first?.part.start ?? -1) - 7.6) < 0.001)
        #expect(abs((secondVisible.first?.part.end ?? -1) - 8.6) < 0.001)

        // Seeking across the discontinuity replays segment 1 then segment 2 on the presentation timeline.
        textTrack.flushDecodedFrames(seekTarget: 1.4 + 8.0, onPresentationTimeline: true)
        textTrack.putPacket(packet: try subtitlePacket(textAsset, at: 2.4, duration: 1.0, text: "seg1 cue"))
        #expect(textTrack.outputRenderQueue.count == 0, "Segment 1 preroll cue must be filtered out")
        let seg2SeekPacket = try subtitlePacket(textAsset, at: 2.0, duration: 1.0, text: "seg2 cue")
        seg2SeekPacket.presentationOffset = CMTime(value: 7000, timescale: 1000)
        seg2SeekPacket.startsTimestampDiscontinuity = true
        textTrack.putPacket(packet: seg2SeekPacket)
        let soughtVisible = textTrack.outputRenderQueue.search { $0.part == 8.0 }
        #expect(soughtVisible.map { $0.part.text?.string } == ["seg2 cue"])

        // 2. Bitmap subtitle (DVB) decoded via SubtitleDecode with a non-zero
        //    HLS presentationOffset.
        let dvbPacketData = Self.minimalDVBSubtitlePacket()
        var dvbParams = AVCodecParameters()
        dvbParams.codec_type = AVMEDIA_TYPE_SUBTITLE
        dvbParams.codec_id = AV_CODEC_ID_DVB_SUBTITLE
        let dvbAsset = try #require(FFmpegAssetTrack(codecpar: dvbParams))
        dvbAsset.timebase = Timebase(num: 1, den: 90_000)
        dvbAsset.startTime = CMTime(value: 90_000, timescale: 90_000) // 1.0s container start
        let dvbDecoder = SubtitleDecode(assetTrack: dvbAsset, options: KSOptions())
        defer { dvbDecoder.shutdown() }

        let dvbPacket = Packet()
        let core = try #require(dvbPacket.corePacket)
        try #require(av_new_packet(core, Int32(dvbPacketData.count)) == 0)
        dvbPacketData.withUnsafeBytes { raw in
            if let base = raw.baseAddress?.assumingMemoryBound(to: UInt8.self), let dst = core.pointee.data {
                dst.update(from: base, count: raw.count)
            }
        }
        core.pointee.pts = 180_000 // raw 2.0s
        core.pointee.dts = 180_000
        dvbPacket.assetTrack = dvbAsset
        dvbPacket.presentationOffset = CMTime(value: 630_000, timescale: 90_000) // +7.0s

        var decodedBitmap: SubtitleFrame?
        dvbDecoder.decodeFrame(from: dvbPacket) { result in
            decodedBitmap = try? result.get() as? SubtitleFrame
        }
        let bitmapFrame = try #require(decodedBitmap)
        #expect(bitmapFrame.part.image != nil)
        // Continuous cue start: (2.0 + 7.0) - 1.0 = 8.0s, page_time_out = 30s -> 38.0s
        #expect(abs(bitmapFrame.part.start - 8.0) < 0.01)
        #expect(abs(bitmapFrame.part.end - 38.0) < 0.01)
        #expect(bitmapFrame.timestamp == 810_000)
    }

    /// Minimal ETSI EN 300 743 DVB bitmap subtitle display set encoded by
    /// FFmpeg's `dvbsub` encoder (8x4 white bitmap, page_time_out = 30s).
    private static func minimalDVBSubtitlePacket() -> Data {
        Data([
            0x0F, 0x10, 0x00, 0x01, 0x00, 0x08, 0x1E, 0x0B, 0x00, 0xFF, 0x00, 0x00, 0x00, 0x00,
            0x0F, 0x12, 0x00, 0x01, 0x00, 0x0E, 0x00, 0x0F, 0x00, 0x5F, 0x10, 0x80, 0x80, 0xFF,
            0x01, 0x5F, 0xEB, 0x80, 0x80, 0x00, 0x0F, 0x11, 0x00, 0x01, 0x00, 0x10, 0x00, 0x07,
            0x00, 0x08, 0x00, 0x04, 0x4B, 0x00, 0x00, 0x03, 0x00, 0x00, 0x00, 0x00, 0xF0, 0x00,
            0x0F, 0x13, 0x00, 0x01, 0x00, 0x1B, 0x00, 0x00, 0x01, 0x00, 0x0A, 0x00, 0x0A, 0x11,
            0x10, 0xB1, 0x00, 0xF0, 0x11, 0x10, 0xB1, 0x00, 0xF0, 0x11, 0x10, 0xB1, 0x00, 0xF0,
            0x11, 0x10, 0xB1, 0x00, 0xF0, 0x0F, 0x80, 0x00, 0x01, 0x00, 0x00,
        ])
    }

    @Test func inBandClosedCaptionsDiscoverWithoutAutoSelectAndPreserveStableTrackID() throws {
        let fixtureURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/cea608-only.mp4")

        var formatCtx: UnsafeMutablePointer<AVFormatContext>?
        try #require(avformat_open_input(&formatCtx, fixtureURL.path, nil, nil) == 0)
        defer { avformat_close_input(&formatCtx) }
        let ctx = try #require(formatCtx)
        try #require(avformat_find_stream_info(ctx, nil) >= 0)

        let videoStream = try #require((0 ..< Int(ctx.pointee.nb_streams)).compactMap { ctx.pointee.streams[$0] }
            .first { $0.pointee.codecpar?.pointee.codec_type == AVMEDIA_TYPE_VIDEO })
        let videoTrack = try #require(FFmpegAssetTrack(stream: videoStream, containerStartTime: .zero, selectionChanged: {}))
        defer {
            videoTrack.closedCaptionsTrack?.detachStream()
            videoTrack.closedCaptionsTrack?.subtitle?.shutdown()
            videoTrack.closedCaptionsTrack = nil
            videoTrack.detachStream()
        }

        let options = KSOptions()
        options.hardwareDecode = false
        options.autoSelectEmbedSubtitle = false

        let decoder = FFmpegDecode(assetTrack: videoTrack, options: options, forceSoftware: true)
        defer { decoder.shutdown() }

        while true {
            let packet = Packet()
            let raw = try #require(packet.corePacket)
            if av_read_frame(ctx, raw) < 0 { break }
            guard raw.pointee.stream_index == videoTrack.trackID else { continue }
            packet.assetTrack = videoTrack
            packet.presentationOffset = CMTime(value: 2000, timescale: 1000)
            decoder.decodeFrame(from: packet) { _ in }
        }
        decoder.drain(whileValid: { true }) { _ in }

        let ccTrack = try #require(videoTrack.closedCaptionsTrack)
        #expect(ccTrack.trackID == FFmpegAssetTrack.closedCaptionsTrackID(forVideoTrackID: videoTrack.trackID))
        #expect(ccTrack.trackID >= FFmpegAssetTrack.closedCaptionsTrackIDBase)
        #expect(ccTrack.trackID != videoTrack.trackID)
        #expect(ccTrack.codecName == "eia_608")
        #expect(!ccTrack.isEnabled, "In-band CEA-608 track must start unselected when autoSelectEmbedSubtitle is false")

        // Synthetic CC track has no AVStream yet must allow manual enable/disable until detached.
        ccTrack.isEnabled = true
        #expect(ccTrack.isEnabled)
        ccTrack.isEnabled = false
        #expect(!ccTrack.isEnabled)

        // Presentation offset from the video packet must propagate onto the CEA-608 cue.
        var dumped: [(Double, Double, String?)] = []
        while let f = ccTrack.subtitle?.outputRenderQueue.pop() {
            dumped.append((f.part.start, f.part.end, f.part.text?.string))
        }
        #expect(
            dumped.contains { $0.2?.contains("HELLO CC") == true && abs($0.0 - 2.1) < 0.05 },
            "Unexpected CEA-608 decoded cues: \(dumped)"
        )
    }

    @Test func hlsPreAnchorPostDiscontinuitySubtitleDefersAndDisplaysAtAnchoredTime() throws {
        var textParams = AVCodecParameters()
        textParams.codec_type = AVMEDIA_TYPE_SUBTITLE
        textParams.codec_id = AV_CODEC_ID_SUBRIP
        let subAsset = try #require(FFmpegAssetTrack(codecpar: textParams))
        subAsset.timebase = Timebase(num: 1, den: 1000)
        subAsset.startTime = .zero
        let options = KSOptions()
        let subTrack = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        subTrack.timestampsMayDiscontinue = true
        defer { subTrack.shutdown() }
        subTrack.decode()

        let origin = CMTime(seconds: 1.4, preferredTimescale: 90_000)
        var timeline = HLSPresentationTimeline(
            discontinuities: [CMTime(seconds: 7.0, preferredTimescale: 90_000)],
            playlistOrigin: origin
        )
        let step = CMTime(seconds: 0.1, preferredTimescale: 90_000)
        let videoStream: Int32 = 0
        let audioStream: Int32 = 1
        let subtitleStream: Int32 = 2

        // Segment 1 runs 1.4s .. 8.3s (offset 0).
        _ = timeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        _ = timeline.apply(dts: origin, duration: step, pts: origin, stream: audioStream)
        let seg1End = CMTime(seconds: 8.3, preferredTimescale: 90_000)
        _ = timeline.apply(dts: seg1End, duration: step, pts: seg1End, stream: videoStream)
        _ = timeline.apply(dts: seg1End, duration: step, pts: seg1End, stream: audioStream)

        // Post-discontinuity subtitle packet (raw 1.5s, needing +7.0s offset)
        // arrives BEFORE the first post-discontinuity audio/video packet.
        let postResetPacket = try subtitlePacket(subAsset, at: 1.5, duration: 1.0, text: "post-reset cue")
        let immediate = timeline.routeSubtitle(packet: postResetPacket, stream: subtitleStream)
        #expect(immediate.isEmpty, "Post-discontinuity subtitle before audio/video anchor must be deferred")
        #expect(timeline.pendingSubtitleCount == 1)

        // First post-discontinuity video packet arrives (raw 1.4s -> offset +7.0s).
        let priorOffset = timeline.currentOffset
        let v2 = timeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        #expect(abs(v2.offset.seconds - 7.0) < 0.001 && v2.startsDiscontinuity)
        let drained = timeline.drainReadyPendingSubtitles(offsetChanged: v2.offset != priorOffset)
        #expect(drained.count == 1)
        #expect(timeline.pendingSubtitleCount == 0)

        let (resolvedPacket, mapped) = try #require(drained.first)
        #expect(abs(mapped.offset.seconds - 7.0) < 0.001)
        resolvedPacket.presentationOffset = mapped.offset
        resolvedPacket.startsTimestampDiscontinuity = mapped.startsDiscontinuity
        subTrack.putPacket(packet: resolvedPacket)

        // Must NOT display at raw 1.5s; must display at anchored 8.5s..9.5s.
        #expect(subTrack.outputRenderQueue.search { $0.part == 1.6 }.isEmpty)
        let visible = subTrack.outputRenderQueue.search { $0.part == 8.6 }
        #expect(visible.map { $0.part.text?.string } == ["post-reset cue"])
        #expect(abs((visible.first?.part.start ?? -1) - 8.5) < 0.01)
        #expect(abs((visible.first?.part.end ?? -1) - 9.5) < 0.01)

        // Forward-jump discontinuity (8.4s -> raw 20.0s, offset -11.6s) also defers
        // a subtitle packet arriving before the first video/audio packet of segment 2.
        var forwardTimeline = HLSPresentationTimeline(
            discontinuities: [CMTime(seconds: 7.0, preferredTimescale: 90_000)],
            playlistOrigin: origin
        )
        _ = forwardTimeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        _ = forwardTimeline.apply(dts: seg1End, duration: step, pts: seg1End, stream: videoStream)
        let forwardSub = try subtitlePacket(subAsset, at: 20.5, duration: 1.0, text: "forward-jump cue")
        #expect(forwardTimeline.routeSubtitle(packet: forwardSub, stream: subtitleStream).isEmpty)
        let priorFwd = forwardTimeline.currentOffset
        let fwdV2 = forwardTimeline.apply(
            dts: CMTime(seconds: 20.0, preferredTimescale: 90_000),
            duration: step,
            pts: CMTime(seconds: 20.0, preferredTimescale: 90_000),
            stream: videoStream
        )
        let fwdDrained = forwardTimeline.drainReadyPendingSubtitles(offsetChanged: fwdV2.offset != priorFwd)
        #expect(fwdDrained.count == 1)
        #expect(abs((fwdDrained.first?.1.offset.seconds ?? 0) - (-11.6)) < 0.01)

        // Seek / restart clears deferred packets without leaking them across epochs.
        let leaked = try subtitlePacket(subAsset, at: 1.5, duration: 1.0, text: "discarded on seek")
        var seekTimeline = HLSPresentationTimeline(
            discontinuities: [CMTime(seconds: 7.0, preferredTimescale: 90_000)],
            playlistOrigin: origin
        )
        _ = seekTimeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        _ = seekTimeline.apply(dts: seg1End, duration: step, pts: seg1End, stream: videoStream)
        #expect(seekTimeline.routeSubtitle(packet: leaked, stream: subtitleStream).isEmpty)
        #expect(seekTimeline.pendingSubtitleCount == 1)
        seekTimeline.restart(discontinuities: [CMTime(seconds: 7.0, preferredTimescale: 90_000)])
        #expect(seekTimeline.pendingSubtitleCount == 0)

        // EOF drains any deferred subtitle packet instead of losing it.
        var eofTimeline = HLSPresentationTimeline(playlistOrigin: origin)
        _ = eofTimeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        _ = eofTimeline.apply(dts: seg1End, duration: step, pts: seg1End, stream: videoStream)
        let tailSub = try subtitlePacket(subAsset, at: 1.5, duration: 1.0, text: "eof cue")
        #expect(eofTimeline.routeSubtitle(packet: tailSub, stream: subtitleStream).isEmpty)
        let eofDrained = eofTimeline.drainAllPendingSubtitles()
        #expect(eofDrained.count == 1)
        #expect(eofTimeline.pendingSubtitleCount == 0)
    }

    @Test func hlsNearScheduledBoundaryDefersSmallBackwardSubtitleAndPreservesOutgoingCue() throws {
        var textParams = AVCodecParameters()
        textParams.codec_type = AVMEDIA_TYPE_SUBTITLE
        textParams.codec_id = AV_CODEC_ID_SUBRIP
        let subAsset = try #require(FFmpegAssetTrack(codecpar: textParams))
        subAsset.timebase = Timebase(num: 1, den: 1000)
        subAsset.startTime = .zero
        let options = KSOptions()
        let subTrack = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        subTrack.timestampsMayDiscontinue = true
        defer { subTrack.shutdown() }
        subTrack.decode()

        // Short 1.0s segment: origin 0.0s, scheduled #EXT-X-DISCONTINUITY at 1.0s,
        // media currently at 0.95s, and NO prior subtitle packet on stream 2.
        let origin = CMTime.zero
        let step = CMTime(seconds: 0.05, preferredTimescale: 90_000)
        let videoStream: Int32 = 0
        let subtitleStream: Int32 = 2
        var timeline = HLSPresentationTimeline(
            discontinuities: [CMTime(seconds: 1.0, preferredTimescale: 90_000)],
            playlistOrigin: origin
        )
        _ = timeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        let at095 = CMTime(seconds: 0.95, preferredTimescale: 90_000)
        _ = timeline.apply(dts: at095, duration: step, pts: at095, stream: videoStream)

        // Incoming segment-2 subtitle at raw 0.85s (backwardDelta = 0.10s < 0.25s,
        // no prior subtitle cue) arrives BEFORE seg-2 A/V (raw 0.0s).
        let incomingCue = try subtitlePacket(subAsset, at: 0.85, duration: 0.5, text: "seg2-small-reset")
        let immediate = timeline.routeSubtitle(packet: incomingCue, stream: subtitleStream)
        #expect(immediate.isEmpty, "Small backward subtitle near scheduled boundary must defer until A/V anchors")
        #expect(timeline.pendingSubtitleCount == 1)

        // First seg-2 A/V packet resets to raw 0.0s -> anchors offset +1.0s.
        let priorOffset = timeline.currentOffset
        let seg2Video = timeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        #expect(abs(seg2Video.offset.seconds - 1.0) < 0.001 && seg2Video.startsDiscontinuity)
        let drained = timeline.drainReadyPendingSubtitles(offsetChanged: seg2Video.offset != priorOffset)
        #expect(drained.count == 1)

        let (resolvedIncoming, mappedIncoming) = try #require(drained.first)
        #expect(abs(mappedIncoming.offset.seconds - 1.0) < 0.001)
        resolvedIncoming.presentationOffset = mappedIncoming.offset
        resolvedIncoming.startsTimestampDiscontinuity = mappedIncoming.startsDiscontinuity
        subTrack.putPacket(packet: resolvedIncoming)
        #expect(subTrack.outputRenderQueue.search { $0.part == 0.9 }.isEmpty)
        let visible = subTrack.outputRenderQueue.search { $0.part == 1.9 }
        #expect(visible.map { $0.part.text?.string } == ["seg2-small-reset"])
        #expect(abs((visible.first?.part.start ?? -1) - 1.85) < 0.01)

        // Outgoing seg-1 cue at raw 0.96s (in the same window near 1.0s) stays at 0.96s,
        // and a cue right on the boundary edge (raw 0.99s, deferred before A/V) also
        // maps to 0.99s via previousEpochFallback once seg-2 A/V arrives.
        var outgoingTimeline = HLSPresentationTimeline(
            discontinuities: [CMTime(seconds: 1.0, preferredTimescale: 90_000)],
            playlistOrigin: origin
        )
        _ = outgoingTimeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        _ = outgoingTimeline.apply(dts: at095, duration: step, pts: at095, stream: videoStream)
        let outgoing096 = try subtitlePacket(subAsset, at: 0.96, duration: 0.2, text: "seg1-096")
        let immediate096 = outgoingTimeline.routeSubtitle(packet: outgoing096, stream: subtitleStream)
        #expect(immediate096.count == 1)
        #expect(abs((immediate096.first?.1.offset.seconds ?? -1) - 0.0) < 0.001)

        let outgoing099 = try subtitlePacket(subAsset, at: 0.99, duration: 0.2, text: "seg1-099")
        #expect(outgoingTimeline.routeSubtitle(packet: outgoing099, stream: subtitleStream).isEmpty)
        let priorOut = outgoingTimeline.currentOffset
        let outSeg2 = outgoingTimeline.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        let drainedOut = outgoingTimeline.drainReadyPendingSubtitles(offsetChanged: outSeg2.offset != priorOut)
        #expect(drainedOut.count == 1)
        #expect(abs((drainedOut.first?.1.offset.seconds ?? -1) - 0.0) < 0.001)

        // Late outgoing cue (0.96s arriving when A/V is already at 0.98s, within
        // small 0.05s mux jitter near the 1.0s boundary) must NOT shift to 1.96s:
        // (a) standalone -> dispatches immediately at 0.96s,
        // (b) queued behind an earlier pending cue on the same stream -> still
        //     maps to 0.96s via previousEpochFallback when seg-2 A/V anchors.
        let at098 = CMTime(seconds: 0.98, preferredTimescale: 90_000)
        var lateStandalone = HLSPresentationTimeline(
            discontinuities: [CMTime(seconds: 1.0, preferredTimescale: 90_000)],
            playlistOrigin: origin
        )
        _ = lateStandalone.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        _ = lateStandalone.apply(dts: at095, duration: step, pts: at095, stream: videoStream)
        _ = lateStandalone.apply(dts: at098, duration: step, pts: at098, stream: videoStream)
        let late096Standalone = try subtitlePacket(subAsset, at: 0.96, duration: 0.2, text: "late-096-standalone")
        let immediateLate = lateStandalone.routeSubtitle(packet: late096Standalone, stream: subtitleStream)
        #expect(immediateLate.count == 1, "0.02s mux jitter behind media must dispatch immediately on outgoing epoch")
        #expect(abs((immediateLate.first?.1.offset.seconds ?? -1) - 0.0) < 0.001)

        var lateQueued = HLSPresentationTimeline(
            discontinuities: [CMTime(seconds: 1.0, preferredTimescale: 90_000)],
            playlistOrigin: origin
        )
        _ = lateQueued.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        _ = lateQueued.apply(dts: at095, duration: step, pts: at095, stream: videoStream)
        let earlierEdge = try subtitlePacket(subAsset, at: 0.99, duration: 0.2, text: "earlier-099")
        #expect(lateQueued.routeSubtitle(packet: earlierEdge, stream: subtitleStream).isEmpty)
        _ = lateQueued.apply(dts: at098, duration: step, pts: at098, stream: videoStream)
        let late096Queued = try subtitlePacket(subAsset, at: 0.96, duration: 0.2, text: "late-096-queued")
        #expect(lateQueued.routeSubtitle(packet: late096Queued, stream: subtitleStream).isEmpty)
        let priorLate = lateQueued.currentOffset
        let lateSeg2 = lateQueued.apply(dts: origin, duration: step, pts: origin, stream: videoStream)
        let drainedLate = lateQueued.drainReadyPendingSubtitles(offsetChanged: lateSeg2.offset != priorLate)
        #expect(drainedLate.count == 2)
        #expect(abs((drainedLate[0].1.offset.seconds) - 0.0) < 0.001)
        #expect(abs((drainedLate[1].1.offset.seconds) - 0.0) < 0.001, "Queued 0.96s outgoing cue at media 0.98s must stay at 0.96s, not 1.96s")
    }

    @Test func staleInFlightCEA608PacketFromOlderSeekGenerationIsDroppedAfterFlush() throws {
        var videoParams = AVCodecParameters()
        videoParams.codec_type = AVMEDIA_TYPE_VIDEO
        videoParams.codec_id = AV_CODEC_ID_H264
        let videoAsset = try #require(FFmpegAssetTrack(codecpar: videoParams))
        videoAsset.timebase = Timebase(num: 1, den: 1000)

        let options = KSOptions()
        options.autoSelectEmbedSubtitle = true
        let ccTrack = try #require(FFmpegAssetTrack(closedCaptionsFor: videoAsset, options: options))
        let ccSubtitle = try #require(ccTrack.subtitle)
        defer {
            ccTrack.detachStream()
            ccSubtitle.shutdown()
        }

        let spy = CountingSubtitleDecoder(text: "epoch-cue")
        ccSubtitle.decoderMap[ccTrack.trackID] = spy
        ccSubtitle.setMinimumTimelineEpoch(1)

        // Seek advances the caption track to epoch 2 and sets state = .flush.
        ccSubtitle.flushDecodedFrames(seekTarget: 5.0, onPresentationTimeline: false, timelineEpoch: 2)
        #expect(ccSubtitle.currentTimelineEpoch == 2)

        // A stale in-flight CEA-608 packet from pre-seek video decode (epoch 1)
        // arrives after the seek flush: it must be dropped without consuming
        // `.flush` or touching the flushed decoder.
        let staleCaption = try subtitlePacket(ccTrack, at: 1.0, duration: 1.0, text: "stale-pre-seek")
        staleCaption.timelineEpoch = 1
        ccSubtitle.putPacket(packet: staleCaption)
        #expect(spy.decodeCount == 0, "Stale pre-seek caption packet must not reach decoder")
        #expect(spy.flushCount == 0, "Stale pre-seek caption packet must not consume the pending .flush")
        #expect(ccSubtitle.outputRenderQueue.count == 0)

        // First valid post-seek caption packet (epoch 2) flushes the codec and decodes cleanly.
        let freshCaption = try subtitlePacket(ccTrack, at: 6.0, duration: 1.0, text: "post-seek")
        freshCaption.timelineEpoch = 2
        ccSubtitle.putPacket(packet: freshCaption)
        #expect(spy.flushCount == 1)
        #expect(spy.decodeCount == 1)
        #expect(ccSubtitle.outputRenderQueue.count == 1)

        // Also verify FFmpegDecode.decodeFrame stops emitting CEA-608 when
        // whileValid() turns false (concurrent seek flush during video decode).
        let fixtureURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/cea608-only.mp4")
        var formatCtx: UnsafeMutablePointer<AVFormatContext>?
        try #require(avformat_open_input(&formatCtx, fixtureURL.path, nil, nil) == 0)
        defer { avformat_close_input(&formatCtx) }
        let ctx = try #require(formatCtx)
        try #require(avformat_find_stream_info(ctx, nil) >= 0)
        let videoStream = try #require((0 ..< Int(ctx.pointee.nb_streams)).compactMap { ctx.pointee.streams[$0] }
            .first { $0.pointee.codecpar?.pointee.codec_type == AVMEDIA_TYPE_VIDEO })
        let liveVideo = try #require(FFmpegAssetTrack(stream: videoStream, containerStartTime: .zero, selectionChanged: {}))
        defer {
            liveVideo.closedCaptionsTrack?.detachStream()
            liveVideo.closedCaptionsTrack?.subtitle?.shutdown()
            liveVideo.closedCaptionsTrack = nil
            liveVideo.detachStream()
        }
        let decoder = FFmpegDecode(assetTrack: liveVideo, options: options, forceSoftware: true)
        defer { decoder.shutdown() }
        while true {
            let packet = Packet()
            let raw = try #require(packet.corePacket)
            if av_read_frame(ctx, raw) < 0 { break }
            guard raw.pointee.stream_index == liveVideo.trackID else { continue }
            packet.assetTrack = liveVideo
            packet.timelineEpoch = 1
            decoder.decodeFrame(from: packet, whileValid: { false }) { _ in }
        }
        #expect(liveVideo.closedCaptionsTrack == nil, "Invalidated video decode must not create or feed closed captions")
    }

    @Test func seamlessLoopDoesNotBleedTrailingCycle1CaptionsIntoCycle2() throws {
        var videoParams = AVCodecParameters()
        videoParams.codec_type = AVMEDIA_TYPE_VIDEO
        videoParams.codec_id = AV_CODEC_ID_H264
        let videoAsset = try #require(FFmpegAssetTrack(codecpar: videoParams))
        videoAsset.timebase = Timebase(num: 1, den: 1000)

        let options = KSOptions()
        options.autoSelectEmbedSubtitle = true
        let ccTrack = try #require(FFmpegAssetTrack(closedCaptionsFor: videoAsset, options: options))
        let ccSubtitle = try #require(ccTrack.subtitle)
        defer {
            ccTrack.detachStream()
            ccSubtitle.shutdown()
        }

        let decoder = EchoSubtitleDecoder()
        ccSubtitle.decoderMap[ccTrack.trackID] = decoder
        ccSubtitle.setMinimumTimelineEpoch(1)

        // At seamless-loop demux EOF, demux-fed tracks enter `isLoopModel = true`
        // while `ccSubtitle` stays in `.decoding` (NOT `isLoopModel`) so trailing
        // cycle-1 captions emitted while video drains stay in cycle 1.
        #expect(!ccSubtitle.isLoopModel)
        let trailingCycle1 = try subtitlePacket(ccTrack, at: 9.5, duration: 0.5, text: "cycle1-tail")
        trailingCycle1.timelineEpoch = 1
        ccSubtitle.putPacket(packet: trailingCycle1)
        let cycle1Cues = ccSubtitle.outputRenderQueue.search { $0.part == 9.6 }.compactMap { $0.part.text?.string }
        #expect(cycle1Cues == ["cycle1-tail"], "Trailing cycle-1 caption must decode into cycle 1, not wait in cycle 2")

        // Video finishes draining cycle 1; handleCodecDidFinished flushes
        // `ccSubtitle` and advances its epoch to 2 BEFORE cycle 2 decodes.
        ccSubtitle.flushDecodedFrames(seekTarget: 0, onPresentationTimeline: false, timelineEpoch: 2)
        #expect(ccSubtitle.outputRenderQueue.count == 0, "Cycle-1 captions must be cleared before cycle 2 begins")

        // A stray late cycle-1 caption packet (epoch 1) cannot bleed into cycle 2.
        let lateCycle1 = try subtitlePacket(ccTrack, at: 9.8, duration: 0.5, text: "late-cycle1-bleed")
        lateCycle1.timelineEpoch = 1
        ccSubtitle.putPacket(packet: lateCycle1)
        #expect(ccSubtitle.outputRenderQueue.count == 0)

        // Cycle-2 captions (epoch 2) flush the CEA-608 codec and decode cleanly.
        let cycle2Start = try subtitlePacket(ccTrack, at: 0.2, duration: 1.0, text: "cycle2-head")
        cycle2Start.timelineEpoch = 2
        ccSubtitle.putPacket(packet: cycle2Start)
        let cycle2Cues = ccSubtitle.outputRenderQueue.search { $0.part == 0.5 }.compactMap { $0.part.text?.string }
        #expect(cycle2Cues == ["cycle2-head"])
    }

    @Test func adaptiveVideoVariantSwitchPreservesSelectedClosedCaptionsAcrossVariantsAndTimebases() throws {
        let fixtureURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/cea608-only.mp4")

        func openVideoTrack(trackID: Int32, registry: ClosedCaptionsRegistry) throws -> (UnsafeMutablePointer<AVFormatContext>, FFmpegAssetTrack) {
            var formatCtx: UnsafeMutablePointer<AVFormatContext>?
            try #require(avformat_open_input(&formatCtx, fixtureURL.path, nil, nil) == 0)
            let ctx = try #require(formatCtx)
            try #require(avformat_find_stream_info(ctx, nil) >= 0)
            let stream = try #require((0 ..< Int(ctx.pointee.nb_streams)).compactMap { ctx.pointee.streams[$0] }
                .first { $0.pointee.codecpar?.pointee.codec_type == AVMEDIA_TYPE_VIDEO })
            let track = try #require(FFmpegAssetTrack(stream: stream, containerStartTime: .zero, selectionChanged: {}))
            track.trackID = trackID
            track.closedCaptionsRegistry = registry
            return (ctx, track)
        }

        let registry = ClosedCaptionsRegistry()
        defer { registry.reset() }

        let (ctx1, variant1) = try openVideoTrack(trackID: 0, registry: registry)
        defer {
            variant1.detachStream()
            var mutableCtx: UnsafeMutablePointer<AVFormatContext>? = ctx1
            avformat_close_input(&mutableCtx)
        }
        let (ctx2, variant2) = try openVideoTrack(trackID: 2, registry: registry)
        defer {
            variant2.detachStream()
            var mutableCtx: UnsafeMutablePointer<AVFormatContext>? = ctx2
            avformat_close_input(&mutableCtx)
        }
        variant1.isEnabled = true
        variant2.isEnabled = false

        let options = KSOptions()
        options.hardwareDecode = false
        options.autoSelectEmbedSubtitle = false

        // Decode variant 1 -> discovers shared CEA-608 track (unselected initially).
        let decoder1 = FFmpegDecode(assetTrack: variant1, options: options, forceSoftware: true)
        defer { decoder1.shutdown() }
        while true {
            let packet = Packet()
            let raw = try #require(packet.corePacket)
            if av_read_frame(ctx1, raw) < 0 { break }
            guard raw.pointee.stream_index == 0 else { continue }
            packet.assetTrack = variant1
            decoder1.decodeFrame(from: packet) { _ in }
        }
        decoder1.drain(whileValid: { true }) { _ in }

        let ccTrack = try #require(variant1.closedCaptionsTrack)
        #expect(ccTrack.trackID == FFmpegAssetTrack.closedCaptionsTrackIDBase)
        #expect(!ccTrack.isEnabled)

        // User selects CEA-608 captions on variant 1.
        ccTrack.isEnabled = true
        #expect(ccTrack.isEnabled)

        // Simulate adaptive video switch to variant 2 (different stream ID).
        variant1.isEnabled = false
        variant2.isEnabled = true
        #expect(variant2.closedCaptionsTrack === ccTrack, "New video variant must share the same logical CEA-608 track")
        #expect(ccTrack.isEnabled, "Adaptive video switch must preserve the user's CEA-608 selection")
        #expect(ccTrack.trackID == FFmpegAssetTrack.closedCaptionsTrackIDBase)

        // Clear variant 1 cues and decode variant 2 at +5.0s presentation offset.
        ccTrack.subtitle?.outputRenderQueue.flush()
        let decoder2 = FFmpegDecode(assetTrack: variant2, options: options, forceSoftware: true)
        defer { decoder2.shutdown() }
        while true {
            let packet = Packet()
            let raw = try #require(packet.corePacket)
            if av_read_frame(ctx2, raw) < 0 { break }
            guard raw.pointee.stream_index == 0 else { continue }
            packet.assetTrack = variant2
            packet.presentationOffset = CMTime(value: 5000, timescale: 1000)
            decoder2.decodeFrame(from: packet) { _ in }
        }
        decoder2.drain(whileValid: { true }) { _ in }

        var variant2Cues: [(Double, Double, String?)] = []
        while let f = ccTrack.subtitle?.outputRenderQueue.pop() {
            variant2Cues.append((f.part.start, f.part.end, f.part.text?.string))
        }
        #expect(
            variant2Cues.contains { $0.2?.contains("HELLO CC") == true && abs($0.0 - 5.1) < 0.05 },
            "Variant 2 must continue decoding CEA-608 into the selected shared track: \(variant2Cues)"
        )
    }

    @Test func assStyleDialogueMarginsInlineAlignmentsAndPlayRes() throws {
        let source = """
        \u{FEFF}[Script Info]
        ; Leading comment line
        ScriptType: v4.00+
        PlayResX: 1920
        PlayResY: 1080

        [Aegisub Project Garbage]
        Last Style Storage: Default

        [V4+ Styles]
        Format: Name, Fontname, Fontsize, PrimaryColour, Alignment, MarginL, MarginR, MarginV
        Style: Default,Helvetica,48,&H00FFFFFF,2,20,25,30
        Style: TopSign,Helvetica,40,&H0000FFFF,8,40,45,50

        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: 0,0:00:01.00,0:00:02.00,TopSign,,0,0,0,,Inherited top
        Dialogue: 0,0:00:02.00,0:00:03.00,*TopSign,,80,0,90,,Star style override
        Dialogue: 0,0:00:03.00,0:00:04.00,Unknown,,45,55,65,,Orphan margins
        Dialogue: 0,0:00:04.00,0:00:05.00,Default,,0,0,0,,{\\an1}AN1
        Dialogue: 0,0:00:05.00,0:00:06.00,Default,,0,0,0,,{\\an2}AN2
        Dialogue: 0,0:00:06.00,0:00:07.00,Default,,0,0,0,,{\\an3}AN3
        Dialogue: 0,0:00:07.00,0:00:08.00,Default,,0,0,0,,{\\an4}AN4
        Dialogue: 0,0:00:08.00,0:00:09.00,Default,,0,0,0,,{\\an5}AN5
        Dialogue: 0,0:00:09.00,0:00:10.00,Default,,0,0,0,,{\\an6}AN6
        Dialogue: 0,0:00:10.00,0:00:11.00,Default,,0,0,0,,{\\an7}AN7
        Dialogue: 0,0:00:11.00,0:00:12.00,Default,,0,0,0,,{\\an8 }AN8
        Dialogue: 0,0:00:12.00,0:00:13.00,Default,,0,0,0,,Trailing{\\an9}
        Dialogue: 0,0:00:13.00,0:00:14.00,TopSign,,0,0,0,,{\\an1}Reset{\\an0} back
        Dialogue: 0,0:00:14.00,0:00:15.00,Default,,0,0,0,,{\\a6\\alpha&H80&}Legacy top
        Dialogue: 0,0:00:15.00,0:00:16.00,Default,,0,0,0,,{\\a11}Legacy mid right
        Dialogue: 0,0:00:16.00,0:00:17.00,Default,,0,0,0,,{\\an7}{\\pos(320,180)}Positioned
        Dialogue: 0,0:00:17.00,0:00:18.00,Default,,0,0,0,,{\\pos(NaN,10)}Plain after
        """
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(source.utf8))
        #expect(subtitle.parts.count == 17)

        let expectedPlayRes = CGSize(width: 1920, height: 1080)
        for part in subtitle.parts {
            #expect(part.textPosition?.playRes == expectedPlayRes)
        }

        // 0: Inherited from TopSign
        let p0 = try #require(subtitle.parts[0].textPosition)
        #expect(p0.verticalAlign == .top && p0.horizontalAlign == .center)
        #expect(p0.leftMargin == 40 && p0.rightMargin == 45 && p0.verticalMargin == 50)

        // 1: *TopSign resolves to TopSign; non-zero Dialogue MarginL/MarginV override while 0 MarginR inherits
        let p1 = try #require(subtitle.parts[1].textPosition)
        #expect(p1.verticalAlign == .top && p1.horizontalAlign == .center)
        #expect(p1.leftMargin == 80 && p1.rightMargin == 45 && p1.verticalMargin == 90)

        // 2: Unknown style still preserves Dialogue margins
        let p2 = try #require(subtitle.parts[2].textPosition)
        #expect(p2.verticalAlign == .bottom && p2.horizontalAlign == .center)
        #expect(p2.leftMargin == 45 && p2.rightMargin == 55 && p2.verticalMargin == 65)

        // 3..11: All nine `\an1`..`\an9` alignments (including trailing space and trailing block)
        let expectedGrid: [(VerticalAlignment, HorizontalAlignment)] = [
            (.bottom, .leading), (.bottom, .center), (.bottom, .trailing),
            (.center, .leading), (.center, .center), (.center, .trailing),
            (.top, .leading), (.top, .center), (.top, .trailing),
        ]
        for (offset, expected) in expectedGrid.enumerated() {
            let pos = try #require(subtitle.parts[3 + offset].textPosition)
            #expect(pos.verticalAlign == expected.0 && pos.horizontalAlign == expected.1)
        }
        #expect(subtitle.parts[11].text?.string == "Trailing")

        // 12: `\an0` resets back to TopSign's style alignment (`.top, .center`)
        let p12 = try #require(subtitle.parts[12].textPosition)
        #expect(p12.verticalAlign == .top && p12.horizontalAlign == .center)

        // 13..14: Legacy `\a6` (top-center) ignoring `\alpha`, and `\a11` (center-trailing)
        let p13 = try #require(subtitle.parts[13].textPosition)
        #expect(p13.verticalAlign == .top && p13.horizontalAlign == .center)
        let p14 = try #require(subtitle.parts[14].textPosition)
        #expect(p14.verticalAlign == .center && p14.horizontalAlign == .trailing)

        // 15: `\an7\pos(320,180)`
        let p15 = try #require(subtitle.parts[15].textPosition)
        #expect(p15.verticalAlign == .top && p15.horizontalAlign == .leading)
        #expect(p15.pos == CGPoint(x: 320, y: 180))

        // 16: No cross-cue leakage from prior `\an7`/`\pos`, and non-finite `\pos` rejected
        let p16 = try #require(subtitle.parts[16].textPosition)
        #expect(p16.verticalAlign == .bottom && p16.horizontalAlign == .center)
        #expect(p16.leftMargin == 20 && p16.rightMargin == 25 && p16.verticalMargin == 30)
        #expect(p16.pos == nil)
    }

    @Test func ssaV4StylesMapLegacyAlignmentValues() throws {
        let source = """
        [Script Info]
        ScriptType: v4.00
        PlayResX: 640
        PlayResY: 480
        [V4 Styles]
        Format: Name, Alignment, MarginL, MarginR, MarginV
        Style: TopLeft,5,12,14,16
        Style: TopCenter,6,12,14,16
        Style: TopRight,7,12,14,16
        Style: MidLeft,9,12,14,16
        Style: MidCenter,10,12,14,16
        Style: MidRight,11,12,14,16
        [Events]
        Format: Marked, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: Marked=0,0:00:01.00,0:00:02.00,TopLeft,,0,0,0,,A
        Dialogue: Marked=0,0:00:02.00,0:00:03.00,TopCenter,,0,0,0,,B
        Dialogue: Marked=0,0:00:03.00,0:00:04.00,TopRight,,0,0,0,,C
        Dialogue: Marked=0,0:00:04.00,0:00:05.00,MidLeft,,0,0,0,,D
        Dialogue: Marked=0,0:00:05.00,0:00:06.00,MidCenter,,0,0,0,,E
        Dialogue: Marked=0,0:00:06.00,0:00:07.00,MidRight,,0,0,0,,F
        """
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(source.utf8))
        let expected: [(VerticalAlignment, HorizontalAlignment)] = [
            (.top, .leading), (.top, .center), (.top, .trailing),
            (.center, .leading), (.center, .center), (.center, .trailing),
        ]
        #expect(subtitle.parts.count == expected.count)
        for (part, align) in zip(subtitle.parts, expected) {
            let pos = try #require(part.textPosition)
            #expect(pos.verticalAlign == align.0 && pos.horizontalAlign == align.1)
            #expect(pos.playRes == CGSize(width: 640, height: 480))
        }
    }

    @Test func subtitleDecodePropagatesASSTextPositionFromFFmpegHeaderAndPackets() throws {
        // Include a trailing NUL inside `extradata_size` to verify `decodeHeader`
        // trims NUL bytes and keeps `eventKeys` ("Text") intact.
        let headerString = """
        [Script Info]
        ScriptType: v4.00+
        PlayResX: 1920
        PlayResY: 1080

        [V4+ Styles]
        Format: Name, Fontname, Fontsize, PrimaryColour, Alignment, MarginL, MarginR, MarginV
        Style: Default,Helvetica,48,&H00FFFFFF,2,30,30,40
        Style: TopTitle,Helvetica,54,&H0000FFFF,8,60,60,70

        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        """
        var headerBytes = Array(headerString.utf8)
        headerBytes.append(0)

        let extradata = try #require(av_mallocz(headerBytes.count + Int(AV_INPUT_BUFFER_PADDING_SIZE)))
            .assumingMemoryBound(to: UInt8.self)
        headerBytes.withUnsafeBufferPointer { buf in
            if let base = buf.baseAddress {
                extradata.update(from: base, count: buf.count)
            }
        }
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_ASS
        parameters.extradata = extradata
        parameters.extradata_size = Int32(headerBytes.count)
        defer { av_free(extradata) }

        let track = try #require(FFmpegAssetTrack(codecpar: parameters))
        track.timebase = Timebase(num: 1, den: 1000)
        let decoder = SubtitleDecode(assetTrack: track, options: KSOptions())
        defer { decoder.shutdown() }

        func decodeASS(_ line: String, at seconds: TimeInterval) throws -> SubtitlePart {
            let packet = Packet()
            let core = try #require(packet.corePacket)
            let bytes = Array(line.utf8)
            try #require(av_new_packet(core, Int32(bytes.count)) == 0)
            let dst = try #require(core.pointee.data)
            bytes.withUnsafeBufferPointer { buf in
                if let base = buf.baseAddress {
                    dst.update(from: base, count: buf.count)
                }
            }
            core.pointee.pts = Int64((seconds * 1000).rounded())
            core.pointee.dts = core.pointee.pts
            core.pointee.duration = 1000
            packet.assetTrack = track
            var decoded: SubtitleFrame?
            decoder.decodeFrame(from: packet) { result in
                decoded = try? result.get() as? SubtitleFrame
            }
            return try #require(decoded).part
        }

        let topPart = try decodeASS("0,0,TopTitle,,0,0,0,,Opening Title", at: 1.0)
        #expect(topPart.text?.string == "Opening Title")
        #expect(topPart.textPosition?.verticalAlign == .top)
        #expect(topPart.textPosition?.horizontalAlign == .center)
        #expect(topPart.textPosition?.leftMargin == 60)
        #expect(topPart.textPosition?.rightMargin == 60)
        #expect(topPart.textPosition?.verticalMargin == 70)
        #expect(topPart.textPosition?.playRes == CGSize(width: 1920, height: 1080))

        let overridePart = try decodeASS("1,0,Default,,15,90,55,,{\\an3}Right Footnote", at: 2.0)
        #expect(overridePart.text?.string == "Right Footnote")
        #expect(overridePart.textPosition?.verticalAlign == .bottom)
        #expect(overridePart.textPosition?.horizontalAlign == .trailing)
        #expect(overridePart.textPosition?.leftMargin == 15)
        #expect(overridePart.textPosition?.rightMargin == 90)
        #expect(overridePart.textPosition?.verticalMargin == 55)
        #expect(overridePart.textPosition?.playRes == CGSize(width: 1920, height: 1080))

        // Verify no alignment or margin state leaks into the subsequent Default cue.
        let defaultPart = try decodeASS("2,0,Default,,0,0,0,,Back to Default", at: 3.0)
        #expect(defaultPart.text?.string == "Back to Default")
        #expect(defaultPart.textPosition?.verticalAlign == .bottom)
        #expect(defaultPart.textPosition?.horizontalAlign == .center)
        #expect(defaultPart.textPosition?.leftMargin == 30)
        #expect(defaultPart.textPosition?.rightMargin == 30)
        #expect(defaultPart.textPosition?.verticalMargin == 40)
        #expect(defaultPart.textPosition?.playRes == CGSize(width: 1920, height: 1080))

        // Verify FFmpeg ASS packet Layer field is preserved.
        let layeredPart = try decodeASS("3,7,TopTitle,,0,0,0,,{\\pos(960,540)}Foreground", at: 4.0)
        #expect(layeredPart.text?.string == "Foreground")
        #expect(layeredPart.textPosition?.layer == 7)
        #expect(layeredPart.textPosition?.pos == CGPoint(x: 960, y: 540))
    }

    @Test func assOmittedPlayResResolvesDefault384x288And4To3() throws {
        // 1. Only PlayResY: 288 -> 384x288.
        let onlyY = KSSubtitle()
        try onlyY.parse(data: Data("""
        [Script Info]
        ScriptType: v4.00+
        PlayResY: 288
        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\\pos(192,144)}Center
        """.utf8))
        #expect(onlyY.parts.first?.textPosition?.playRes == CGSize(width: 384, height: 288))

        // 2. Only PlayResX: 640 -> 640x480.
        let onlyX = KSSubtitle()
        try onlyX.parse(data: Data("""
        [Script Info]
        ScriptType: v4.00+
        PlayResX: 640
        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,OnlyX
        """.utf8))
        #expect(onlyX.parts.first?.textPosition?.playRes == CGSize(width: 640, height: 480))

        // 3. Neither PlayResX nor PlayResY -> default 384x288.
        let neither = KSSubtitle()
        try neither.parse(data: Data("""
        [Script Info]
        ScriptType: v4.00+
        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,NoPlayRes
        """.utf8))
        #expect(neither.parts.first?.textPosition?.playRes == CGSize(width: 384, height: 288))
    }

    @Test func assCaseInsensitiveFormatKeysParseStylesEventsAndFFmpegHeader() throws {
        // Lowercase `[V4+ Styles]` and `[Events]` format keys.
        let lowerASS = KSSubtitle()
        try lowerASS.parse(data: Data("""
        [Script Info]
        ScriptType: v4.00+
        playresx: 1280
        playresy: 720
        [V4+ Styles]
        format: name, fontname, fontsize, primarycolour, bold, alignment, marginl, marginr, marginv
        Style: TopSign,Courier,32,&H0000FFFF,1,9,24,36,48
        [Events]
        format: layer, start, end, style, name, marginl, marginr, marginv, effect, text
        Dialogue: 4,0:00:01.00,0:00:02.50,TopSign,,0,0,0,,Lowercase keys
        Dialogue: 2,0:00:01.00,0:00:02.50,TopSign,,12,0,0,,Same start second
        """.utf8))
        #expect(lowerASS.parts.count == 2)
        // Equal-start cues preserve script arrival order (stable sort).
        #expect(lowerASS.parts.map { $0.text?.string } == ["Lowercase keys", "Same start second"])

        let first = try #require(lowerASS.parts.first)
        #expect(first.start == 1.0 && first.end == 2.5)
        let firstPos = try #require(first.textPosition)
        #expect(firstPos.layer == 4)
        #expect(firstPos.verticalAlign == .top && firstPos.horizontalAlign == .trailing)
        #expect(firstPos.leftMargin == 24 && firstPos.rightMargin == 36 && firstPos.verticalMargin == 48)
        #expect(firstPos.playRes == CGSize(width: 1280, height: 720))
        let font = try #require(first.text?.attribute(.font, at: 0, effectiveRange: nil) as? NSFont)
        #expect(font.fontName.contains("Courier"))
        #expect(font.pointSize == 32)
        #expect(font.fontDescriptor.symbolicTraits.contains(.bold))

        let secondPos = try #require(lowerASS.parts[1].textPosition)
        #expect(secondPos.layer == 2)
        #expect(secondPos.leftMargin == 12 && secondPos.rightMargin == 36 && secondPos.verticalMargin == 48)

        // Legacy `[V4 Styles]` with uppercase format keys.
        let upperSSA = KSSubtitle()
        try upperSSA.parse(data: Data("""
        [Script Info]
        ScriptType: v4.00
        [V4 Styles]
        FORMAT: NAME, ALIGNMENT, MARGINL, MARGINR, MARGINV
        Style: Default,6,15,20,25
        [Events]
        FORMAT: MARKED, START, END, STYLE, TEXT
        Dialogue: Marked=0,0:00:02.00,0:00:03.00,Default,Legacy Upper
        """.utf8))
        let legacyPart = try #require(upperSSA.parts.first)
        #expect(legacyPart.text?.string == "Legacy Upper")
        #expect(legacyPart.textPosition?.verticalAlign == .top)
        #expect(legacyPart.textPosition?.horizontalAlign == .center)
        #expect(legacyPart.textPosition?.leftMargin == 15)
        #expect(legacyPart.textPosition?.rightMargin == 20)
        #expect(legacyPart.textPosition?.verticalMargin == 25)

        // Direct `[String: String].parseASSStyle` works with both lowercase and PascalCase keys.
        let directLower = [
            "fontname": "Helvetica",
            "fontsize": "22",
            "bold": "-1",
            "alignment": "7",
            "marginl": "18",
            "marginr": "22",
            "marginv": "26",
        ].parseASSStyle()
        #expect((directLower.attrs[.font] as? NSFont)?.pointSize == 22)
        #expect((directLower.attrs[.font] as? NSFont)?.fontDescriptor.symbolicTraits.contains(.bold) == true)
        #expect(directLower.textPosition.verticalAlign == .top)
        #expect(directLower.textPosition.horizontalAlign == .leading)
        #expect(directLower.textPosition.leftMargin == 18)
        #expect(directLower.textPosition.rightMargin == 22)
        #expect(directLower.textPosition.verticalMargin == 26)

        // FFmpeg `SubtitleDecode` header with lowercase `[Events] format:`.
        let headerString = """
        [Script Info]
        ScriptType: v4.00+
        PlayResX: 1920
        PlayResY: 1080
        [V4+ Styles]
        format: name, alignment, marginl, marginr, marginv
        Style: Default,8,40,50,60
        [Events]
        format: layer, start, end, style, name, marginl, marginr, marginv, effect, text
        """
        let headerBytes = Array(headerString.utf8)
        let extradata = try #require(av_mallocz(headerBytes.count + Int(AV_INPUT_BUFFER_PADDING_SIZE)))
            .assumingMemoryBound(to: UInt8.self)
        headerBytes.withUnsafeBufferPointer { buf in
            if let base = buf.baseAddress {
                extradata.update(from: base, count: buf.count)
            }
        }
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_SUBTITLE
        parameters.codec_id = AV_CODEC_ID_ASS
        parameters.extradata = extradata
        parameters.extradata_size = Int32(headerBytes.count)
        defer { av_free(extradata) }

        let track = try #require(FFmpegAssetTrack(codecpar: parameters))
        track.timebase = Timebase(num: 1, den: 1000)
        let decoder = SubtitleDecode(assetTrack: track, options: KSOptions())
        defer { decoder.shutdown() }

        let packet = Packet()
        let core = try #require(packet.corePacket)
        let lineBytes = Array("0,3,Default,,0,0,0,,Decoded Lowercase".utf8)
        try #require(av_new_packet(core, Int32(lineBytes.count)) == 0)
        let dst = try #require(core.pointee.data)
        lineBytes.withUnsafeBufferPointer { buf in
            if let base = buf.baseAddress {
                dst.update(from: base, count: buf.count)
            }
        }
        core.pointee.pts = 1000
        core.pointee.dts = 1000
        core.pointee.duration = 1000
        packet.assetTrack = track
        var decoded: SubtitleFrame?
        decoder.decodeFrame(from: packet) { result in
            decoded = try? result.get() as? SubtitleFrame
        }
        let decodedPart = try #require(decoded).part
        #expect(decodedPart.text?.string == "Decoded Lowercase")
        #expect(decodedPart.textPosition?.layer == 3)
        #expect(decodedPart.textPosition?.verticalAlign == .top)
        #expect(decodedPart.textPosition?.leftMargin == 40)
    }

    @Test func assMissingStyleFallsBackToScriptDefaultStyle() throws {
        for defaultStyleName in ["Default", "*Default", "default"] {
            let subtitle = KSSubtitle()
            try subtitle.parse(data: Data("""
            [Script Info]
            ScriptType: v4.00+
            PlayResX: 1920
            PlayResY: 1080
            [V4+ Styles]
            Format: Name, Fontname, Fontsize, PrimaryColour, Bold, Alignment, MarginL, MarginR, MarginV
            Style: \(defaultStyleName),Courier,36,&H0000FFFF,1,9,32,44,56
            [Events]
            Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
            Dialogue: 0,0:00:01.00,0:00:02.00,MissingStyle,,0,0,0,,Fallback missing
            Dialogue: 0,0:00:02.00,0:00:03.00,,,0,0,0,,Fallback empty
            """.utf8))
            #expect(subtitle.parts.count == 2)
            for part in subtitle.parts {
                let pos = try #require(part.textPosition)
                #expect(pos.verticalAlign == .top && pos.horizontalAlign == .trailing)
                #expect(pos.leftMargin == 32 && pos.rightMargin == 44 && pos.verticalMargin == 56)
                let font = try #require(part.text?.attribute(.font, at: 0, effectiveRange: nil) as? NSFont)
                #expect(font.fontName.contains("Courier"))
                #expect(font.pointSize == 36)
                #expect(font.fontDescriptor.symbolicTraits.contains(.bold))
                #expect(part.text?.attribute(.foregroundColor, at: 0, effectiveRange: nil) != nil)
            }
        }
    }
}

private final class CountingSubtitleDecoder: DecodeProtocol {
    let text: String
    var decodeCount = 0
    var flushCount = 0

    init(text: String) {
        self.text = text
    }

    func decode() {}

    func decodeFrame(from packet: Packet, completionHandler: @escaping (Result<MEFrame, Error>) -> Void) {
        decodeCount += 1
        let start = packet.cmtime.isNumeric ? packet.cmtime.seconds : 0
        let frame = SubtitleFrame(part: SubtitlePart(start, start + 1, text), timebase: packet.timebase)
        frame.timestamp = packet.timestamp
        completionHandler(.success(frame))
    }

    func doFlushCodec() {
        flushCount += 1
    }

    func shutdown() {}
}

private final class EchoSubtitleDecoder: DecodeProtocol {
    func decode() {}

    func decodeFrame(from packet: Packet, completionHandler: @escaping (Result<MEFrame, Error>) -> Void) {
        let start = packet.cmtime.isNumeric ? packet.cmtime.seconds : 0
        let duration = packet.duration > 0 ? packet.timebase.cmtime(for: packet.duration).seconds : 1.0
        var text = ""
        if let raw = packet.corePacket?.pointee, let data = raw.data, raw.size > 0 {
            let bytes = UnsafeBufferPointer(start: data, count: Int(raw.size))
            text = String(decoding: bytes, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        let frame = SubtitleFrame(part: SubtitlePart(start, start + duration, text), timebase: packet.timebase)
        frame.timestamp = packet.timestamp
        completionHandler(.success(frame))
    }

    func doFlushCodec() {}

    func shutdown() {}
}
