import AppKit
import AudioToolbox
import AVFoundation
import Libavfilter
import Libavutil
import Metal
import Testing
@testable import KSPlayer

struct SwiftSafetyTests {
    @MainActor
    @Test(.enabled(if: MetalRender.device != nil))
    func packedMetalPipelinesMatchTheirRenderTargets() throws {
        let device = try #require(MetalRender.device)
        let queue = try #require(device.makeCommandQueue())
        let sourceDescriptor = MTLTextureDescriptor.texture2DDescriptor(pixelFormat: .bgra8Unorm, width: 8, height: 8, mipmapped: false)
        sourceDescriptor.usage = [.renderTarget, .shaderRead]
        let source = try #require(device.makeTexture(descriptor: sourceDescriptor))
        let command = try #require(queue.makeCommandBuffer())
        let clearPass = MTLRenderPassDescriptor()
        clearPass.colorAttachments[0].texture = source
        clearPass.colorAttachments[0].loadAction = .clear
        clearPass.colorAttachments[0].storeAction = .store
        clearPass.colorAttachments[0].clearColor = MTLClearColorMake(1, 1, 1, 1)
        let clear = try #require(command.makeRenderCommandEncoder(descriptor: clearPass))
        clear.endEncoding()

        let formats: [(Int32, MTLPixelFormat)] = [(8, .bgra8Unorm), (10, .bgr10a2Unorm), (16, .rgba16Float)]
        for display in [DisplayEnum.plane, .vr] {
            var pipelines = Set<ObjectIdentifier>()
            for (depth, format) in formats {
                #expect(KSOptions.colorPixelFormat(bitDepth: depth) == format)
                let pipeline = try #require(display.pipeline(planeCount: 1, bitDepth: depth))
                #expect(pipelines.insert(ObjectIdentifier(pipeline)).inserted)

                let descriptor = MTLTextureDescriptor.texture2DDescriptor(pixelFormat: format, width: 8, height: 8, mipmapped: false)
                descriptor.usage = .renderTarget
                let target = try #require(device.makeTexture(descriptor: descriptor))
                let pass = MTLRenderPassDescriptor()
                pass.colorAttachments[0].texture = target
                pass.colorAttachments[0].loadAction = .clear
                pass.colorAttachments[0].storeAction = .store
                let encoder = try #require(command.makeRenderCommandEncoder(descriptor: pass))
                encoder.setRenderPipelineState(pipeline)
                encoder.setFragmentTexture(source, index: 0)
                display.set(encoder: encoder)
                encoder.endEncoding()
            }
        }
        command.commit()
        command.waitUntilCompleted()
        #expect(command.status == .completed)
    }

    @Test func ffmpegBufferArgumentsHandleUnknownSampleFormats() {
        var params = AVBufferSrcParameters()
        params.sample_rate = 48_000
        params.time_base = AVRational(num: 1, den: 48_000)
        params.ch_layout = .defaultValue
        for format in [AV_SAMPLE_FMT_NONE.rawValue, Int32.max] {
            params.format = format
            #expect(params.arg.contains("sample_fmt=none:"))
        }
        params.format = AV_SAMPLE_FMT_FLTP.rawValue
        #expect(params.arg.contains("sample_fmt=fltp:"))
    }

    @MainActor
    @Test func audioGraphClearsUnwrittenSamplesWhenTheFormatChanges() throws {
        let expected = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let changed = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        #expect(expected.channelLayout == nil)
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: expected)
        let source = SwiftSafetyAudioSource([
            audioFrame(format: expected, sample: 0.25),
            audioFrame(format: changed, sample: 0.75),
        ])
        graph.renderSource = source

        #expect(renderSamples(graph.audioPlayerShouldInputData) == [0.25, 0, 0, 0])
        #expect(source.frames.isEmpty)
    }

    @MainActor
    @Test func audioUnitClearsUnwrittenSamplesWhenTheFormatChanges() async throws {
        let expected = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let changed = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        #expect(expected.channelLayout == nil)
        // GenericOutput supports manual rendering without a physical output route.
        let player = AudioUnitPlayer { description in
            description.componentSubType = kAudioUnitSubType_GenericOutput
            return AudioComponentFindNext(nil, &description)
        }
        player.prepare(audioFormat: expected)
        let source = SwiftSafetyAudioSource([
            audioFrame(format: expected, sample: 0.25),
            audioFrame(format: changed, sample: 0.75),
        ])
        player.renderSource = source

        #expect(renderSamples(player.audioPlayerShouldInputData) == [0.25, 0, 0, 0])
        #expect(source.frames.isEmpty)
        player.flush()
        // The format change queued by the previous callback must not undo the flush.
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        source.frames = [audioFrame(format: expected, sample: 0.5)]
        #expect(renderSamples(player.audioPlayerShouldInputData) == [0.5, 0, 0, 0])
        source.frames = [audioFrame(format: expected, sample: 0.5)]
        player.isMuted = true
        #expect(renderSamples(player.audioPlayerShouldInputData) == [0, 0, 0, 0])
        #expect(source.frames.isEmpty)
    }

    @MainActor
    @Test func audioUnitToleratesUnavailableOutput() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let player = AudioUnitPlayer(findOutputComponent: { _ in nil })
        player.prepare(audioFormat: format)
        player.play()
        player.flush()
        player.pause()
        #expect(renderSamples(player.audioPlayerShouldInputData) == [0, 0, 0, 0])
    }

    @Test func malformedM3ULinesTerminateAndPreserveFollowingEntries() {
        // Keep the test bounded even if a regression makes Scanner spin.
        // Use a dedicated thread so parallel Swift Testing jobs cannot starve the parser on DispatchQueue.global().
        let completed = DispatchSemaphore(value: 0)
        Thread {
            defer { completed.signal() }
            for input in ["#EXTINF:-1", "#EXTINF:-1 tvg-id=\"missing comma\"", "#EXTINF:-1 =broken"] {
                #expect(Scanner(string: input).parseM3U() == nil)
            }
            let entries = Data("""
            #EXTM3U
            #EXTINF:-1 tvg-name="Broken entry"
            https://example.com/broken
            #EXTINF:-1 tvg-name="Valid, name", Valid title
            https://example.com/valid
            #EXTINF:0,
            https://example.com/untitled
            """.utf8).parsePlaylist()
            #expect(entries.map(\.0) == ["Valid title", "untitled"])
            #expect(entries.first?.1.absoluteString == "https://example.com/valid")
            #expect(entries.first?.2["tvg-name"] == "Valid, name")
        }.start()
        #expect(completed.wait(timeout: .now() + 15) == .success)
    }

    @Test func subtitleDownloadsIsolateSanitizedNamesAndKeepTheURLOnFailure() throws {
        let files = FileManager.default
        let remote = try #require(URL(string: "https://example.com/subtitle"))
        let first = URLSubtitleInfo(subtitleID: "first", name: "original", url: remote)
        let second = URLSubtitleInfo(subtitleID: "second", name: "original", url: remote)
        let scratch = files.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try files.createDirectory(at: scratch, withIntermediateDirectories: false)
        defer { try? files.removeItem(at: scratch) }
        let temporaryURL = scratch.appendingPathComponent("download")
        let payload = Data("subtitle data".utf8)
        try payload.write(to: temporaryURL)

        for filename in ["", ".", "..", "/", "../..", "bad\0name.srt"] {
            first.storeDownload(filename: filename, temporaryURL: temporaryURL)
            #expect(first.downloadURL == remote)
            #expect(first.name == "original")
            #expect(files.fileExists(atPath: temporaryURL.path))
        }
        first.storeDownload(filename: "../../sample.srt", temporaryURL: temporaryURL)
        let saved = first.downloadURL
        let firstDirectory = saved.deletingLastPathComponent()
        try #require(saved.isFileURL)
        defer { try? files.removeItem(at: firstDirectory) }
        #expect(first.name == "sample.srt")
        #expect(saved.lastPathComponent == "sample.srt")
        #expect(firstDirectory.deletingLastPathComponent().resolvingSymlinksInPath() == files.temporaryDirectory.resolvingSymlinksInPath())
        #expect(try Data(contentsOf: saved) == payload)

        first.storeDownload(filename: "missing.srt", temporaryURL: temporaryURL)
        #expect(first.downloadURL == saved)
        #expect(first.name == "sample.srt")

        try payload.write(to: temporaryURL)
        second.storeDownload(filename: "..\\..\\sample.srt", temporaryURL: temporaryURL)
        try #require(second.downloadURL.isFileURL)
        let secondDirectory = second.downloadURL.deletingLastPathComponent()
        defer { try? files.removeItem(at: secondDirectory) }
        #expect(second.downloadURL.lastPathComponent == "sample.srt")
        #expect(secondDirectory != firstDirectory)
        #expect(try Data(contentsOf: second.downloadURL) == payload)
    }

    @Test func assStyleAndDialogueMarginsRejectNonFiniteValuesAndClampFiniteValues() throws {
        let base = TextPosition()
        for invalid in ["NaN", "Inf", "-Inf"] {
            let style = [
                "MarginL": invalid, "MarginR": invalid, "MarginV": invalid,
                "BorderStyle": "1", "Outline": invalid, "Shadow": invalid, "BackColour": "&H00000000",
            ].parseASSStyle()
            #expect(style.textPosition.leftMargin == base.leftMargin)
            #expect(style.textPosition.rightMargin == base.rightMargin)
            #expect(style.textPosition.verticalMargin == base.verticalMargin)
            #expect(style.attrs[.strokeWidth] == nil)
            #expect(style.attrs[.shadow] == nil)
        }
        let style = [
            "MarginL": "1e300", "MarginR": "-1e300", "MarginV": "9000",
            "BorderStyle": "1", "Outline": "1e300", "Shadow": "1e300", "BackColour": "&H00000000",
        ].parseASSStyle()
        #expect(style.textPosition.leftMargin == 4096)
        #expect(style.textPosition.rightMargin == 0)
        #expect(style.textPosition.verticalMargin == 4096)
        #expect((style.attrs[.strokeWidth] as? NSNumber)?.doubleValue == -100)
        let shadow = try #require(style.attrs[.shadow] as? NSShadow)
        #expect(shadow.shadowOffset == CGSize(width: 100, height: 100))
        #expect(shadow.shadowBlurRadius == 100)

        let ass = """
        [Script Info]
        [V4+ Styles]
        Format: Name, MarginL, MarginR, MarginV
        Style: Default,21,22,23
        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: 0,0:00:01.000,0:00:02.000,Default,,NaN,Inf,-Inf,,Inherited
        Dialogue: 0,0:00:03.000,0:00:04.000,Default,,1e300,-1e300,0,,Clamped
        """
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(ass.utf8))
        let positions = subtitle.parts.compactMap(\.textPosition)
        #expect(positions.map(\.leftMargin) == [21, 4096])
        #expect(positions.map(\.rightMargin) == [22, 0])
        #expect(positions.map(\.verticalMargin) == [23, 23])
    }

    @Test func assInlineStylesClampShadowExpansionAndObliqueness() throws {
        let cases: [(String, Double?, CGFloat?)] = [
            ("NaN", nil, nil), ("Inf", nil, nil), ("-Inf", nil, nil),
            ("1e300", 4, 100), ("-1e300", -4, 0), ("2", 2, 2),
        ]
        for (input, expectedStyle, expectedShadow) in cases {
            var position = TextPosition()
            let text = "{\\b\(input)\\i\(input)\\shad\(input)}text"
                .build(textPosition: &position)
            let attrs = text.attributes(at: 0, effectiveRange: nil)
            #expect((attrs[.expansion] as? NSNumber)?.doubleValue == expectedStyle)
            #expect((attrs[.obliqueness] as? NSNumber)?.doubleValue == expectedStyle)
            let shadow = attrs[.shadow] as? NSShadow
            #expect(shadow?.shadowBlurRadius == expectedShadow)
            #expect(shadow?.shadowOffset.width == expectedShadow)
            #expect(shadow?.shadowOffset.height == expectedShadow)
        }
    }

    @Test func timebasePositionHandlesInvalidAndOverflowingArithmetic() {
        let timebase = Timebase(num: 2, den: 1000)
        #expect(timebase.getPosition(from: 1.251) == 625)
        #expect(timebase.getPosition(from: -1.251) == -625)
        #expect(Timebase(num: 0, den: 1000).getPosition(from: 1) == 0)
        for seconds in [Double.nan, .infinity, -.infinity, .greatestFiniteMagnitude, -.greatestFiniteMagnitude] {
            #expect(timebase.getPosition(from: seconds) == 0)
        }
        #expect(timebase.getPosition(from: 1e100) == Int64.max)
        #expect(timebase.getPosition(from: -1e100) == Int64.min)
        #expect(Timebase.defaultValue.getPosition(from: Double(Int64.max)) == Int64.max)
        #expect(Timebase.defaultValue.getPosition(from: Double(Int64.min)) == Int64.min)
    }

    private func audioFrame(format: AVAudioFormat, sample: Float) -> AudioFrame {
        let frame = AudioFrame(dataSize: MemoryLayout<Float>.size, audioFormat: format)
        frame.numberOfSamples = 1
        frame.data[0]?.withMemoryRebound(to: Float.self, capacity: 1) { $0.pointee = sample }
        return frame
    }

    private func renderSamples(_ render: (UnsafeMutableAudioBufferListPointer, UInt32) -> Void) -> [Float] {
        var samples: [Float] = [-1, -1, -1, -1]
        samples.withUnsafeMutableBytes { bytes in
            var bufferList = AudioBufferList(mNumberBuffers: 1, mBuffers: AudioBuffer(
                mNumberChannels: 1, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress
            ))
            withUnsafeMutablePointer(to: &bufferList) {
                render(UnsafeMutableAudioBufferListPointer($0), 4)
            }
        }
        return samples
    }
}

private final class SwiftSafetyAudioSource: OutputRenderSourceDelegate {
    var frames: [AudioFrame]

    init(_ frames: [AudioFrame]) {
        self.frames = frames
    }

    func getAudioOutputRender() -> AudioFrame? { frames.isEmpty ? nil : frames.removeFirst() }
    func getVideoOutputRender(force _: Bool) -> VideoVTBFrame? { nil }
    func setAudio(time _: CMTime, position _: Int64) {}
    func setVideo(time _: CMTime, position _: Int64) {}
}
