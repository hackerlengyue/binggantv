import AudioToolbox
import AVFoundation
import Foundation
import Libavcodec
import Libavutil
import Metal
import Testing
@testable import KSPlayer

@Suite(.mediaFixture)
struct SwiftCrashRegressionTests {
    @Test func textureRowAlignmentRejectsZeroAndOverflow() {
        #expect(13.alignment(value: 8) == 16)
        #expect(16.alignment(value: 8) == 16)
        #expect(16.alignment(value: 0) == nil)
        #expect(16.alignment(value: -1) == nil)
        #expect(Int.max.alignment(value: 2) == nil)
        #expect(Int.max.alignment(value: Int.max) == Int.max)
        #expect(MTLPixelFormat.rgba16Float.linearTextureRowBytes(width: Int.max) == nil)
    }

    @Test(.enabled(if: MetalRender.device != nil))
    func packed16BitFrameKeepsEightBytesPerPixel() throws {
        let device = try #require(MetalRender.device)
        let alignment = device.minimumLinearTextureAlignment(for: .rgba16Float)
        try #require(alignment > 0)
        let width = max(8, alignment / 4)
        let rowBytes = width * 8
        var storage = av_frame_alloc()
        defer { av_frame_free(&storage) }
        let frame = try #require(storage)
        frame.pointee.format = AV_PIX_FMT_RGBA64LE.rawValue
        frame.pointee.width = Int32(width)
        frame.pointee.height = 2
        try #require(av_frame_get_buffer(frame, 32) == 0)
        let source = try #require(frame.pointee.data.0)
        let sourceStride = Int(frame.pointee.linesize.0)
        source.update(repeating: 0x42, count: rowBytes)
        (source + sourceStride).update(repeating: 0xab, count: rowBytes)

        let pixelBuffer = PixelBuffer(frame: frame.pointee)
        #expect(pixelBuffer.planeCount == 1)
        let texture = try #require(pixelBuffer.textures().first)
        let stride = try #require(rowBytes.alignment(value: alignment))
        #expect(texture.pixelFormat == .rgba16Float)
        #expect(texture.bufferBytesPerRow == stride)
        let buffer = try #require(texture.buffer)
        #expect(buffer.contents().load(fromByteOffset: stride + rowBytes - 1, as: UInt8.self) == 0xab)

        var flipped = frame.pointee
        flipped.data.0 = source + sourceStride
        flipped.linesize.0 = -frame.pointee.linesize.0
        let flippedBuffer = try #require(PixelBuffer(frame: flipped).textures().first?.buffer)
        #expect(flippedBuffer.contents().load(fromByteOffset: stride + rowBytes - 1, as: UInt8.self) == 0x42)

        var truncated = frame.pointee
        truncated.linesize.0 = .max
        #expect(PixelBuffer(frame: truncated).textures().isEmpty)
    }

    @Test(.enabled(if: MetalRender.device != nil))
    func metalRejectsInvalidPlaneArraysAndBufferRanges() throws {
        let device = try #require(MetalRender.device)
        let stride = device.minimumLinearTextureAlignment(for: .r8Unorm)
        try #require(stride > 1)
        let buffer = try #require(device.makeBuffer(length: stride))
        func textures(widths: [Int] = [1], heights: [Int] = [1], buffers: [MTLBuffer?] = [buffer], strides: [Int] = [stride]) -> [MTLTexture] {
            MetalRender.textures(formats: [.r8Unorm], widths: widths, heights: heights, buffers: buffers, lineSizes: strides)
        }
        #expect(textures().count == 1)
        #expect(textures(widths: []).isEmpty)
        #expect(textures(heights: []).isEmpty)
        #expect(textures(buffers: []).isEmpty)
        #expect(textures(strides: []).isEmpty)
        #expect(textures(widths: [0]).isEmpty)
        #expect(textures(widths: [Int.max]).isEmpty)
        #expect(textures(widths: [stride + 1]).isEmpty)
        #expect(textures(heights: [-1]).isEmpty)
        #expect(textures(heights: [2]).isEmpty)
        #expect(textures(strides: [0]).isEmpty)
        #expect(textures(strides: [stride - 1]).isEmpty)
    }

    @MainActor
    @Test(arguments: [0, 1, 8_000, 44_100, 384_000, 384_001, 10_000_000] as [Int32])
    func audioRatesAreSafeForTimePitch(sourceRate: Int32) throws {
        let descriptor = AudioDescriptor(sampleFormat: AV_SAMPLE_FMT_FLTP, sampleRate: sourceRate, channel: .defaultValue)
        let expectedRate = (8_000 ... 384_000).contains(sourceRate) ? sourceRate : 48_000
        #expect(descriptor.sourceSampleRate == (sourceRate > 0 ? sourceRate : 48_000))
        #expect(descriptor.sampleRate == descriptor.sourceSampleRate)
        #expect(descriptor.outputSampleRate == expectedRate)
        #expect(descriptor.audioFormat.sampleRate == Double(expectedRate))
        descriptor.updateAudioFormat()
        let format = descriptor.audioFormat
        try #require(format.sampleRate == Double(expectedRate))

        let engine = AVAudioEngine()
        let source = AVAudioSourceNode(format: format) { silence, _, _, _ in
            silence.pointee = true
            return noErr
        }
        let pitch = AVAudioUnitTimePitch()
        pitch.rate = 1.25
        try engine.enableManualRenderingMode(.offline, format: format, maximumFrameCount: 256)
        engine.attach(source)
        engine.attach(pitch)
        engine.connect(source, to: pitch, format: format)
        engine.connect(pitch, to: engine.mainMixerNode, format: format)
        try engine.start()
        defer { engine.stop() }
        let output = try #require(AVAudioPCMBuffer(pcmFormat: format, frameCapacity: 256))
        #expect(try engine.renderOffline(256, to: output) == .success)
        #expect(output.frameLength == 256)
        #expect(pitch.inputFormat(forBus: 0).sampleRate == format.sampleRate)
    }

    @Test func resamplerConvertsFromTheOriginalRateToTheSafeRate() throws {
        let sourceRate: Int32 = 480_000
        var storage = av_frame_alloc()
        defer { av_frame_free(&storage) }
        let frame = try #require(storage)
        frame.pointee.format = AV_SAMPLE_FMT_FLTP.rawValue
        frame.pointee.sample_rate = sourceRate
        frame.pointee.nb_samples = 4800
        av_channel_layout_default(&frame.pointee.ch_layout, 2)
        try #require(av_frame_get_buffer(frame, 0) == 0)
        try #require(av_samples_set_silence(frame.pointee.extended_data, 0, frame.pointee.nb_samples, 2, AV_SAMPLE_FMT_FLTP) == 0)

        let descriptor = AudioDescriptor(frame: frame.pointee)
        #expect(descriptor == frame.pointee)
        let converter = AudioSwresample(audioDescriptor: descriptor)
        let output = try #require(try converter.change(avframe: frame, hasHDRVivid: false) as? AudioFrame)
        #expect(output.audioFormat.sampleRate == 48_000)
        // FFmpeg keeps a small tail in the filter. 10 ms of input should
        // still produce close to 480 output samples at 48 kHz.
        #expect((400 ... 480).contains(output.numberOfSamples))
    }

    @Test func videoTrackSafelyDescribesInvalidFieldOrderAndDisplaySizes() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_VIDEO
        parameters.codec_id = AV_CODEC_ID_RAWVIDEO
        parameters.field_order = AVFieldOrder(rawValue: 999)
        parameters.width = 320
        parameters.height = 200
        let track = try #require(FFmpegAssetTrack(codecpar: parameters))
        #expect(track.fieldOrder == .unknown)
        #expect(track.description.contains("320x200"))
        for size in [
            CGSize(width: CGFloat.nan, height: 12),
            CGSize(width: 12, height: CGFloat.infinity),
            CGSize(width: 12, height: CGFloat.greatestFiniteMagnitude),
        ] {
            #expect(FFmpegAssetTrack.displayDimensions(for: size) == nil)
        }
        #expect(FFmpegAssetTrack.displayDimensions(for: CGSize(width: 320.25, height: 199.75)) == "320x200")
    }

    @Test func codecNameHandlesProfileSentinel() {
        "codec".withCString { name in
            var descriptor = AVCodecDescriptor()
            descriptor.name = name
            var sentinel = AVProfile(profile: AV_PROFILE_UNKNOWN, name: nil)
            withUnsafePointer(to: &sentinel) { profile in
                descriptor.profiles = profile
                #expect(FFmpegAssetTrack.codecName(for: descriptor) == "codec")
            }
            "profile".withCString { profileName in
                var profile = AVProfile(profile: 1, name: profileName)
                withUnsafePointer(to: &profile) { profile in
                    descriptor.profiles = profile
                    #expect(FFmpegAssetTrack.codecName(for: descriptor) == "codec (profile)")
                }
            }
        }
    }

    @Test func coreAudioRejectsEmptyLayoutsAndReturnsValidDescriptions() throws {
        #expect(kAudioChannelLayoutTag_UseChannelDescriptions.channelLayout == nil)
        #expect(AudioChannelBitmap(rawValue: 0).channelLayout == nil)
        let stereoTag = try #require(kAudioChannelLayoutTag_Stereo.channelLayout)
        defer { stereoTag.deallocate() }
        let stereoBitmap = try #require(AudioChannelBitmap(rawValue: 0b11).channelLayout)
        defer { stereoBitmap.deallocate() }
        for layout in [stereoTag, stereoBitmap] {
            #expect(layout.pointee.mChannelLayoutTag == kAudioChannelLayoutTag_UseChannelDescriptions)
            #expect(layout.channelDescriptions.map(\.mChannelLabel) == [kAudioChannelLabel_Left, kAudioChannelLabel_Right])
        }
    }

    @MainActor
    @Test func audioUnitRejectsUnavailableChannelLayout() {
        let pitch = AVAudioUnitTimePitch()
        let unit = pitch.audioUnit
        var size: UInt32 = 0
        let status = AudioUnitGetPropertyInfo(unit, kAudioUnitProperty_AudioChannelLayout, kAudioUnitScope_Output, 0, &size, nil)
        #expect(status != noErr || size < MemoryLayout<AudioChannelLayout>.size)
        #expect(unit.channelLayout == nil)
        withExtendedLifetime(pitch) {}
    }

    @MainActor
    @Test func subtitleOnlyInputClosesBeforeReportingFailureAndDoesNotStartRecording() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let output = directory.appendingPathComponent("recording.mkv")
        let options = SubtitleOnlyInputOptions()
        options.outputURL = output
        let item = MEPlayerItem(url: directory.appendingPathComponent("input.srt"), options: options)
        let delegate = UnplayableInputDelegate()
        item.delegate = delegate
        defer {
            item.shutdown()
            withExtendedLifetime(delegate) {}
        }

        item.prepareToPlay()
        try await eventually("subtitle-only input failure") { delegate.failed.wait(timeout: .now()) == .success }
        #expect(delegate.error?.code == KSPlayerErrorCode.videoTracksUnplayable.rawValue)
        #expect(options.closed.wait(timeout: .now()) == .success)
        #expect(options.released.wait(timeout: .now()) == .success)
        #expect(options.closed.wait(timeout: .now()) == .timedOut)
        let track = try #require(item.assetTracks.first)
        #expect(track.mediaType == .subtitle)
        #expect(!track.isEnabled)
        #expect(!FileManager.default.fileExists(atPath: output.path))
        item.startRecord(url: output)
        #expect(!FileManager.default.fileExists(atPath: output.path))
    }
}

private final class SubtitleOnlyInputOptions: KSOptions {
    let closed = DispatchSemaphore(value: 0)
    let released = DispatchSemaphore(value: 0)

    override func process(url _: URL) -> AbstractAVIOContext? {
        SubtitleOnlyInput(closed: closed, released: released)
    }
}

private final class SubtitleOnlyInput: AbstractAVIOContext {
    private let closed: DispatchSemaphore
    private let released: DispatchSemaphore
    private let bytes = Data("1\n00:00:00,000 --> 00:00:02,000\nSubtitle only\n\n".utf8)
    private var offset = 0

    init(closed: DispatchSemaphore, released: DispatchSemaphore) {
        self.closed = closed
        self.released = released
        super.init()
    }

    override func read(buffer: UnsafePointer<UInt8>?, size: Int32) -> Int32 {
        guard let buffer, size > 0, offset < bytes.count else { return AVError.eof.code }
        let count = min(Int(size), bytes.count - offset)
        bytes.copyBytes(to: UnsafeMutablePointer(mutating: buffer), from: offset ..< offset + count)
        offset += count
        return Int32(count)
    }

    override func seek(offset: Int64, whence: Int32) -> Int64 {
        let base = whence == SEEK_SET ? 0 : whence == SEEK_CUR ? self.offset : bytes.count
        let (position, overflow) = Int64(base).addingReportingOverflow(offset)
        guard !overflow, (0 ... Int64(bytes.count)).contains(position) else { return -1 }
        self.offset = Int(position)
        return position
    }

    override func fileSize() -> Int64 { Int64(bytes.count) }
    override func close() { closed.signal() }
    deinit { released.signal() }
}

private final class UnplayableInputDelegate: MEPlayerDelegate {
    let failed = DispatchSemaphore(value: 0)
    private(set) var error: NSError?

    func sourceDidOpened(_ item: MEPlayerItem) {}
    func sourceDidChange(_ item: MEPlayerItem, loadingState: LoadingState) {}
    func sourceDidFailed(_ item: MEPlayerItem, error: NSError) {
        self.error = error
        failed.signal()
    }
    func sourceDidFinished(_ item: MEPlayerItem) {}
    func sourceDidChange(oldBitRate: Int64, newBitrate: Int64) {}
}
