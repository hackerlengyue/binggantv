import AudioToolbox
import AVFoundation
import Foundation
import Libavcodec
import Libavformat
import Libavutil
import Metal
import Testing
import VideoToolbox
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

    @Test func resamplerFollowsOutputRouteChangesWithoutMismatchedFrames() throws {
        var storage = av_frame_alloc()
        defer { av_frame_free(&storage) }
        let frame = try #require(storage)
        frame.pointee.format = AV_SAMPLE_FMT_FLTP.rawValue
        frame.pointee.sample_rate = 48_000
        frame.pointee.nb_samples = 480
        av_channel_layout_default(&frame.pointee.ch_layout, 2)
        try #require(av_frame_get_buffer(frame, 0) == 0)
        try #require(av_samples_set_silence(frame.pointee.extended_data, 0, frame.pointee.nb_samples, 2, AV_SAMPLE_FMT_FLTP) == 0)

        let descriptor = AudioDescriptor(frame: frame.pointee)
        let converter = AudioSwresample(audioDescriptor: descriptor)
        let stereo = try #require(try converter.change(avframe: frame, hasHDRVivid: false) as? AudioFrame)
        #expect(stereo.audioFormat.channelCount == descriptor.audioFormat.channelCount)

        // A spatial/route change rewrites the descriptor's output layout while
        // the decode thread converts. Frame allocation and swr_convert must
        // both use the snapshot swrContext was configured with.
        descriptor.setOutputChannelCountForTesting(1)
        let mono = try #require(try converter.change(avframe: frame, hasHDRVivid: false) as? AudioFrame)
        #expect(mono.audioFormat.channelCount == 1)
        #expect(mono.commonFormat == descriptor.audioFormat.commonFormat)

        descriptor.setOutputChannelCountForTesting(2)
        let backToStereo = try #require(try converter.change(avframe: frame, hasHDRVivid: false) as? AudioFrame)
        #expect(backToStereo.audioFormat.channelCount == 2)
    }

    @Test func resamplerSurvivesConcurrentOutputLayoutReconfigurations() throws {
        var storage = av_frame_alloc()
        defer { av_frame_free(&storage) }
        let frame = try #require(storage)
        frame.pointee.format = AV_SAMPLE_FMT_FLTP.rawValue
        frame.pointee.sample_rate = 48_000
        frame.pointee.nb_samples = 480
        av_channel_layout_default(&frame.pointee.ch_layout, 2)
        try #require(av_frame_get_buffer(frame, 0) == 0)
        try #require(av_samples_set_silence(frame.pointee.extended_data, 0, frame.pointee.nb_samples, 2, AV_SAMPLE_FMT_FLTP) == 0)

        let descriptor = AudioDescriptor(frame: frame.pointee)
        let converter = AudioSwresample(audioDescriptor: descriptor)
        let reconfigureDone = DispatchSemaphore(value: 0)
        DispatchQueue.global(qos: .userInitiated).async {
            for i in 0 ..< 300 {
                descriptor.setOutputChannelCountForTesting(i.isMultiple(of: 2) ? 1 : 2)
            }
            reconfigureDone.signal()
        }
        for _ in 0 ..< 300 {
            let output = try #require(try converter.change(avframe: frame, hasHDRVivid: false) as? AudioFrame)
            // Whatever layout the route change installed, the frame must match
            // the format its buffers were allocated with.
            let channelCount = output.audioFormat.channelCount
            #expect(channelCount == 1 || channelCount == 2)
            #expect(output.numberOfSamples > 0)
        }
        #expect(reconfigureDone.wait(timeout: .now() + 10) == .success)
    }

    @Test func gifExportRejectsZeroFramesAndInvalidRangesUpFront() {
        #expect(AVAsset.maxGIFFrameCount == 600)
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try? FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }

        // A zero-frame destination used to trap inside Core Graphics.
        #expect(GIFCreator(savePath: directory.appendingPathComponent("empty.gif"), imagesCount: 0) == nil)

        let asset = AVURLAsset(url: directory.appendingPathComponent("missing.mp4"))
        let output = directory.appendingPathComponent("invalid.gif")
        // Each invalid request must fail exactly once, before any asynchronous
        // image generation starts, and must not create the output file.
        func expectFailure(begin: TimeInterval, end: TimeInterval, interval: TimeInterval) {
            var completions = 0
            var progressCalls = 0
            var error: Error?
            asset.generateGIF(beginTime: begin, endTime: end, interval: interval,
                              savePath: output,
                              progress: { _ in progressCalls += 1 },
                              completion: { completions += 1; error = $0 })
            #expect(completions == 1)
            #expect(error != nil)
            #expect(progressCalls == 0)
        }
        expectFailure(begin: 2, end: 1, interval: 0.2)
        expectFailure(begin: .nan, end: 2, interval: 0.2)
        expectFailure(begin: 0, end: .infinity, interval: 0.2)
        expectFailure(begin: 0, end: 2, interval: 0)
        expectFailure(begin: 0, end: 2, interval: .nan)
        // 5000 frames is far past the hard cap: nothing may be queued.
        expectFailure(begin: 0, end: 1_000, interval: 0.2)
        #expect(!FileManager.default.fileExists(atPath: output.path))
    }

    @Test func deinterlaceFiltersStayOnTheirTrackInsteadOfTheSharedOptions() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_VIDEO
        parameters.codec_id = AV_CODEC_ID_RAWVIDEO
        parameters.field_order = AV_FIELD_TT
        parameters.width = 720
        parameters.height = 480
        let interlaced = try #require(FFmpegAssetTrack(codecpar: parameters))
        parameters.field_order = AV_FIELD_PROGRESSIVE
        let progressive = try #require(FFmpegAssetTrack(codecpar: parameters))

        let options = KSOptions()
        options.autoDeInterlace = true
        options.videoFilters = ["hflip"]
        let hardwareDecode = options.hardwareDecode

        options.process(assetTrack: interlaced)
        #expect(interlaced.forceSoftwareDecode)
        let yadif = try #require(interlaced.additionalVideoFilters.first { $0.hasPrefix("yadif=") })
        #expect(yadif.contains("mode=1"))
        // The shared options are reused by a retry and every item of a
        // playlist; the derived filter and software override must not leak.
        #expect(options.videoFilters == ["hflip"])
        #expect(options.hardwareDecode == hardwareDecode)

        // Re-processing the same track must not stack a second yadif.
        options.process(assetTrack: interlaced)
        #expect(interlaced.additionalVideoFilters.filter { $0.hasPrefix("yadif") }.count == 1)

        let chain = options.videoFilterChain(softwareFrame: true, additional: interlaced.additionalVideoFilters)
        #expect(chain.hasPrefix("hflip"))
        #expect(chain.components(separatedBy: ",").filter { $0.hasPrefix("yadif=") }.count == 1)
        #expect(options.videoFilters == ["hflip"])

        // A progressive track never inherits the interlaced track's filters.
        options.process(assetTrack: progressive)
        #expect(!progressive.forceSoftwareDecode)
        #expect(progressive.additionalVideoFilters.isEmpty)
    }

    @Test func concurrentAudioFilterUpdatesAreSerialized() {
        let options = KSOptions()
        options.audioFilters = ["volume=1"]
        DispatchQueue.concurrentPerform(iterations: 200) { index in
            options.updateAudioFilters { $0 + ["filter_\(index)"] }
        }
        #expect(options.audioFilters.count == 201)
        #expect(options.audioFilters.first == "volume=1")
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

    @Test(.enabled(if: VTIsHardwareDecodeSupported(kCMVideoCodecType_H264)))
    func assetTrackForceSoftwareDecodeBypassesVideoToolbox() throws {
        var config = try #require(Data(base64Encoded: "AULADP/hABhnQsAM2QEBOwEQAAADABAAAAMDKPFCpIABAAVoy4PLIA=="))
        try config.withUnsafeMutableBytes { bytes in
            var parametersPtr = avcodec_parameters_alloc()
            let params = try #require(parametersPtr)
            defer {
                params.pointee.extradata = nil
                params.pointee.extradata_size = 0
                avcodec_parameters_free(&parametersPtr)
            }
            params.pointee.codec_type = AVMEDIA_TYPE_VIDEO
            params.pointee.codec_id = AV_CODEC_ID_H264
            params.pointee.format = AV_PIX_FMT_NV12.rawValue
            params.pointee.width = 256
            params.pointee.height = 144
            params.pointee.extradata = bytes.bindMemory(to: UInt8.self).baseAddress
            params.pointee.extradata_size = Int32(bytes.count)
            let track = try #require(FFmpegAssetTrack(codecpar: params.pointee))

            let options = KSOptions()
            options.hardwareDecode = true
            options.asynchronousDecompression = true
            let playerTrack = SyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: 4, options: options)
            defer { playerTrack.shutdown() }

            // Sanity check: without `forceSoftwareDecode`, hardware VT is selected.
            let hw = try #require(playerTrack.makeHardwareDecode(assetTrack: track))
            hw.shutdown()

            // With per-stream `forceSoftwareDecode` (e.g. rotation filter), VT must be bypassed.
            track.forceSoftwareDecode = true
            track.additionalVideoFilters = ["transpose=clock"]
            #expect(playerTrack.makeHardwareDecode(assetTrack: track) == nil)
            let decoder = playerTrack.makeDecode(assetTrack: track)
            defer { decoder.shutdown() }
            #expect(decoder is FFmpegDecode)
            #expect(!(decoder is VideoToolboxDecode))
        }
    }

    @Test func resamplerReconfiguresWhenOutputFormatChangesWithSameChannelLayout() throws {
        var storage = av_frame_alloc()
        defer { av_frame_free(&storage) }
        let frame = try #require(storage)
        frame.pointee.format = AV_SAMPLE_FMT_FLTP.rawValue
        frame.pointee.sample_rate = 48_000
        frame.pointee.nb_samples = 480
        av_channel_layout_default(&frame.pointee.ch_layout, 2)
        try #require(av_frame_get_buffer(frame, 0) == 0)
        try #require(av_samples_set_silence(frame.pointee.extended_data, 0, frame.pointee.nb_samples, 2, AV_SAMPLE_FMT_FLTP) == 0)

        let stereoLayout = try #require(AVAudioChannelLayout(layoutTag: kAudioChannelLayoutTag_Stereo))
        let stereoS16 = AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: 48_000, interleaved: true, channelLayout: stereoLayout)
        let stereoPlanarF32 = AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: 48_000, interleaved: false, channelLayout: stereoLayout)

        let descriptor = AudioDescriptor(frame: frame.pointee)
        descriptor.setOutputFormatForTesting(stereoS16)
        let converter = AudioSwresample(audioDescriptor: descriptor)

        let first = try #require(try converter.change(avframe: frame, hasHDRVivid: false) as? AudioFrame)
        #expect(first.audioFormat.commonFormat == .pcmFormatInt16)
        #expect(first.audioFormat.isInterleaved)
        #expect(first.data.count == 1)

        // Switch to stereo planar Float32 while keeping the exact same stereo layout.
        descriptor.setOutputFormatForTesting(stereoPlanarF32)
        let second = try #require(try converter.change(avframe: frame, hasHDRVivid: false) as? AudioFrame)
        #expect(second.audioFormat.commonFormat == .pcmFormatFloat32)
        #expect(!second.audioFormat.isInterleaved)
        #expect(second.data.count == 2)
        #expect(second.numberOfSamples > 0)
    }

    @MainActor
    @Test func multiVideoStreamConfiguresSecondInterlacedTrackBeforeDecoderCreation() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let mkvURL = directory.appendingPathComponent("two-video-interlaced.mkv")
        try Self.writeTwoVideoStreamMKV(to: mkvURL)

        // 1. With autoDeInterlace enabled at open, BOTH video streams are configured
        //    so the second interlaced track already has YADIF & forceSoftwareDecode.
        let options = KSOptions()
        options.autoDeInterlace = true
        options.hardwareDecode = true
        options.asynchronousDecompression = true
        let item = MEPlayerItem(url: mkvURL, options: options)
        let delegate = OpenProbeDelegate()
        item.delegate = delegate
        defer {
            item.shutdown()
            withExtendedLifetime(delegate) {}
        }
        item.prepareToPlay()
        try await eventually("multi-video MKV open") { delegate.opened.wait(timeout: .now()) == .success }

        let videos = item.assetTracks.filter { $0.mediaType == .video }.sorted { $0.trackID < $1.trackID }
        try #require(videos.count == 2)
        let firstVideo = videos[0]
        let secondVideo = videos[1]
        #expect(firstVideo.isEnabled)
        #expect(!secondVideo.isEnabled)
        #expect(firstVideo.fieldOrder == .progressive)
        #expect(secondVideo.fieldOrder == .tt)
        #expect(!firstVideo.forceSoftwareDecode)
        #expect(firstVideo.additionalVideoFilters.isEmpty)
        #expect(secondVideo.forceSoftwareDecode)
        #expect(secondVideo.additionalVideoFilters.contains(where: { $0.hasPrefix("yadif=") }))

        _ = item.select(track: secondVideo)
        #expect(secondVideo.isEnabled)
        #expect(!firstVideo.isEnabled)
        #expect(secondVideo.forceSoftwareDecode)
        #expect(secondVideo.additionalVideoFilters.filter { $0.hasPrefix("yadif=") }.count == 1)

        // 2. If autoDeInterlace is enabled after open before switching to the second
        //    interlaced stream, select(track:) configures it before enabling/decoding.
        let deferredOptions = KSOptions()
        deferredOptions.autoDeInterlace = false
        deferredOptions.hardwareDecode = true
        deferredOptions.asynchronousDecompression = true
        let deferredItem = MEPlayerItem(url: mkvURL, options: deferredOptions)
        let deferredDelegate = OpenProbeDelegate()
        deferredItem.delegate = deferredDelegate
        defer {
            deferredItem.shutdown()
            withExtendedLifetime(deferredDelegate) {}
        }
        deferredItem.prepareToPlay()
        try await eventually("deferred multi-video MKV open") { deferredDelegate.opened.wait(timeout: .now()) == .success }

        let deferredVideos = deferredItem.assetTracks.filter { $0.mediaType == .video }.sorted { $0.trackID < $1.trackID }
        try #require(deferredVideos.count == 2)
        let deferredSecond = deferredVideos[1]
        #expect(!deferredSecond.forceSoftwareDecode)
        #expect(deferredSecond.additionalVideoFilters.isEmpty)

        deferredOptions.autoDeInterlace = true
        _ = deferredItem.select(track: deferredSecond)
        #expect(deferredSecond.isEnabled)
        #expect(deferredSecond.forceSoftwareDecode)
        #expect(deferredSecond.additionalVideoFilters.contains(where: { $0.hasPrefix("yadif=") }))

        let playerTrack = SyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: 4, options: deferredOptions)
        defer { playerTrack.shutdown() }
        #expect(playerTrack.makeHardwareDecode(assetTrack: deferredSecond) == nil)
        let decoder = playerTrack.makeDecode(assetTrack: deferredSecond)
        defer { decoder.shutdown() }
        #expect(decoder is FFmpegDecode)
        #expect(!(decoder is VideoToolboxDecode))
    }

    private static func writeTwoVideoStreamMKV(to url: URL) throws {
        var outCtx: UnsafeMutablePointer<AVFormatContext>?
        try #require(avformat_alloc_output_context2(&outCtx, nil, "matroska", url.path) >= 0)
        let ctx = try #require(outCtx)
        defer {
            if ctx.pointee.pb != nil {
                avio_closep(&ctx.pointee.pb)
            }
            avformat_free_context(ctx)
        }

        let width: Int32 = 32
        let height: Int32 = 16
        let fieldOrders: [AVFieldOrder] = [AV_FIELD_PROGRESSIVE, AV_FIELD_TT]
        for order in fieldOrders {
            let stream = try #require(avformat_new_stream(ctx, nil))
            stream.pointee.time_base = AVRational(num: 1, den: 25)
            let codecpar = try #require(stream.pointee.codecpar)
            codecpar.pointee.codec_type = AVMEDIA_TYPE_VIDEO
            codecpar.pointee.codec_id = AV_CODEC_ID_RAWVIDEO
            codecpar.pointee.format = AV_PIX_FMT_YUV420P.rawValue
            codecpar.pointee.width = width
            codecpar.pointee.height = height
            codecpar.pointee.field_order = order
            codecpar.pointee.codec_tag = avcodec_pix_fmt_to_codec_tag(AV_PIX_FMT_YUV420P)
        }

        try #require(avio_open(&ctx.pointee.pb, url.path, AVIO_FLAG_WRITE) >= 0)
        try #require(avformat_write_header(ctx, nil) >= 0)

        let frameSize = Int(width * height * 3 / 2)
        var packetPtr = av_packet_alloc()
        let packet = try #require(packetPtr)
        defer { av_packet_free(&packetPtr) }

        for frameIndex in 0 ..< 4 {
            for streamIndex in 0 ..< 2 {
                try #require(av_new_packet(packet, Int32(frameSize)) == 0)
                if let data = packet.pointee.data {
                    memset(data, 0x80, frameSize)
                }
                packet.pointee.stream_index = Int32(streamIndex)
                let pts = av_rescale_q(Int64(frameIndex), AVRational(num: 1, den: 25), ctx.pointee.streams[streamIndex]!.pointee.time_base)
                packet.pointee.pts = pts
                packet.pointee.dts = pts
                packet.pointee.duration = av_rescale_q(1, AVRational(num: 1, den: 25), ctx.pointee.streams[streamIndex]!.pointee.time_base)
                packet.pointee.flags = AV_PKT_FLAG_KEY
                try #require(av_interleaved_write_frame(ctx, packet) >= 0)
            }
        }
        try #require(av_write_trailer(ctx) >= 0)
    }
}

private final class OpenProbeDelegate: MEPlayerDelegate {
    let opened = DispatchSemaphore(value: 0)
    func sourceDidOpened(_ item: MEPlayerItem) { opened.signal() }
    func sourceDidChange(_ item: MEPlayerItem, loadingState: LoadingState) {}
    func sourceDidFailed(_ item: MEPlayerItem, error: NSError) {}
    func sourceDidFinished(_ item: MEPlayerItem) {}
    func sourceDidChange(oldBitRate: Int64, newBitrate: Int64) {}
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
