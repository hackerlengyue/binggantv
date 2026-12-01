import AVFoundation
import Libavformat
import Metal
import Testing
import VideoToolbox
@testable import KSPlayer

struct VideoFormatChangeTests {
    @Test(.enabled(if: VTIsHardwareDecodeSupported(kCMVideoCodecType_H264)))
    func h264InBandResolutionChange() throws {
        // Two single-frame x264 baseline streams, each with SPS/PPS and an IDR.
        var config = try #require(Data(base64Encoded: "AULADP/hABhnQsAM2QEBOwEQAAADABAAAAMDKPFCpIABAAVoy4PLIA=="))
        let samples = [
            "AAAAGGdCwAzZAQE7ARAAAAMAEAAAAwMo8UKkgAAAAAVoy4PLIAAAAINliIQEvEYoAAqLxwABKNjgAC+tJycnJycnJycnJycnJycnXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXgA==",
            "AAAAGGdCwAzZAUGbARAAAAMAEAAAAwMo8UKkgAAAAAVoy4PLIAAAAMxliIQEvEYoAAqLxwABKNjgAC+tJycnJycnJycnJycnJycnJycnJ11111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111111114A=",
        ]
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
            options.asynchronousDecompression = true
            options.hardwareDecode = true
            let playerTrack = SyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: 4, options: options)
            let probe = try #require(playerTrack.makeHardwareDecode(assetTrack: track))
            probe.shutdown()
            playerTrack.decode()
            defer { playerTrack.shutdown() }
            for (index, sample) in samples.enumerated() {
                let data = try #require(Data(base64Encoded: sample))
                let packet = Packet()
                let core = try #require(packet.corePacket)
                try #require(av_new_packet(core, Int32(data.count)) == 0)
                data.copyBytes(to: try #require(core.pointee.data), count: data.count)
                core.pointee.flags = AV_PKT_FLAG_KEY
                core.pointee.pts = Int64(index)
                packet.assetTrack = track
                playerTrack.putPacket(packet: packet)
                let deadline = Date(timeIntervalSinceNow: 3)
                while playerTrack.frameCount == 0, Date() < deadline {
                    Thread.sleep(forTimeInterval: 0.005)
                }
                let frame = try #require(playerTrack.getOutputRender())
                let expectedSize = index == 0 ? CGSize(width: 256, height: 144) : CGSize(width: 320, height: 192)
                #expect(frame.corePixelBuffer?.size == expectedSize)
                #expect(frame.timestamp == Int64(index))
            }
        }
    }

    @Test(.enabled(if: MetalRender.device != nil))
    func packedTexturesPreserveSourceChannels() throws {
        let supportsSwizzle = MetalRender.device?.supportsFamily(.mac2) == true
        for format in [kCVPixelFormatType_32ARGB, kCVPixelFormatType_32BGRA, kCVPixelFormatType_OneComponent8] {
            var buffer: CVPixelBuffer?
            let attributes = [kCVPixelBufferIOSurfacePropertiesKey: [:]] as CFDictionary
            try #require(CVPixelBufferCreate(nil, 32, 16, format, attributes, &buffer) == kCVReturnSuccess)
            let texture = try #require(buffer?.textures().first)
            switch format {
            case kCVPixelFormatType_32ARGB:
                #expect(texture.pixelFormat == .rgba8Unorm)
                if supportsSwizzle {
                    #expect(texture.swizzle.red == .green && texture.swizzle.green == .blue)
                    #expect(texture.swizzle.blue == .alpha && texture.swizzle.alpha == .red)
                }
            case kCVPixelFormatType_32BGRA:
                #expect(texture.pixelFormat == .bgra8Unorm)
                if supportsSwizzle {
                    #expect(texture.swizzle.red == .red && texture.swizzle.green == .green)
                    #expect(texture.swizzle.blue == .blue && texture.swizzle.alpha == .alpha)
                }
            default:
                #expect(texture.pixelFormat == .r8Unorm)
                if supportsSwizzle {
                    #expect(texture.swizzle.green == .red && texture.swizzle.blue == .red && texture.swizzle.alpha == .one)
                }
            }
        }
    }

    @Test func sdFramesWith709PrimariesUseThe709Matrix() throws {
        var buffer: CVPixelBuffer?
        try #require(CVPixelBufferCreate(nil, 640, 480, kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange, nil, &buffer) == kCVReturnSuccess)
        let frame = try #require(buffer)
        frame.colorPrimaries = kCVImageBufferColorPrimaries_ITU_R_709_2
        #expect(frame.resolvedYCbCrMatrix == kCVImageBufferYCbCrMatrix_ITU_R_709_2)
        frame.yCbCrMatrix = kCVImageBufferYCbCrMatrix_ITU_R_601_4
        #expect(frame.resolvedYCbCrMatrix == kCVImageBufferYCbCrMatrix_ITU_R_601_4)
    }
}

private final class FormatCaptureOptions: KSOptions {
    var currentFormat: CMFormatDescription?
    override func updateVideo(refreshRate: Float, isDovi: Bool, formatDescription: CMFormatDescription?) {
        currentFormat = formatDescription
    }
}

private final class VideoSource: OutputRenderSourceDelegate {
    var frame: VideoVTBFrame?
    func getVideoOutputRender(force: Bool) -> VideoVTBFrame? { frame }
    func getAudioOutputRender() -> AudioFrame? { nil }
    func setAudio(time: CMTime, position: Int64) {}
    func setVideo(time: CMTime, position: Int64) {}
}

extension VideoFormatChangeTests {
    @MainActor @Test func hardwareFramesUseCurrentImageBufferColorAttachments() throws {
        let options = FormatCaptureOptions()
        let view = MetalPlayView(options: options)
        defer { view.invalidate() }
        let source = VideoSource()
        view.renderSource = source
        let resample = VideoSwresample(isDovi: false)
        defer { resample.shutdown() }
        for transfer in [kCVImageBufferTransferFunction_ITU_R_2100_HLG, kCVImageBufferTransferFunction_SMPTE_ST_2084_PQ] {
            var result: CVPixelBuffer?
            try #require(CVPixelBufferCreate(nil, 64, 48, kCVPixelFormatType_420YpCbCr10BiPlanarVideoRange, nil, &result) == noErr)
            let buffer = try #require(result)
            buffer.transferFunction = transfer
            buffer.colorPrimaries = kCVImageBufferColorPrimaries_ITU_R_2020
            var input = AVFrame()
            input.format = AV_PIX_FMT_VIDEOTOOLBOX.rawValue
            input.data.3 = Unmanaged.passUnretained(buffer).toOpaque().assumingMemoryBound(to: UInt8.self)
            source.frame = try #require(resample.change(avframe: &input, hasHDRVivid: false) as? VideoVTBFrame)
            view.readNextFrame()
            let desc = try #require(options.currentFormat)
            #expect(CMVideoFormatDescriptionMatchesImageBuffer(desc, imageBuffer: buffer))
        }
        // Flushing clears the cached format description so a subsequent stream
        // with the same HDR format still reports its format to the new options.
        let nextOptions = FormatCaptureOptions()
        view.flush()
        view.options = nextOptions
        view.readNextFrame()
        #expect(nextOptions.currentFormat != nil)
    }
}
