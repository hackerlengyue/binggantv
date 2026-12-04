import AppKit
import CoreMedia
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
}
