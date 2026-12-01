import CoreVideo
import Libavfilter
import Libavutil
import Testing
@testable import KSPlayer

struct FrameConversionTests {
    private func withFrame(format: AVPixelFormat, _ body: (UnsafeMutablePointer<AVFrame>) throws -> Void) throws {
        var storage = av_frame_alloc()
        defer { av_frame_free(&storage) }
        let frame = try #require(storage)
        frame.pointee.format = format.rawValue
        frame.pointee.width = 32
        frame.pointee.height = 16
        frame.pointee.sample_aspect_ratio = AVRational(num: 1, den: 1)
        try #require(av_frame_get_buffer(frame, 32) == 0)
        try body(frame)
    }

    @Test func tenBitPlanarThumbnailsResizeAndPreserveSampleValues() throws {
        let scale = VideoSwresample(dstWidth: 16, dstHeight: 8, isDovi: false)
        defer { scale.shutdown() }
        let nativeSize = VideoSwresample(isDovi: false)
        defer { nativeSize.shutdown() }
        try withFrame(format: AV_PIX_FMT_YUV420P10LE) { frame in
            let planes = Array(tuple: frame.pointee.data)
            let strides = Array(tuple: frame.pointee.linesize)
            for plane in 0 ..< 3 {
                let base = try #require(planes[plane])
                let height = plane == 0 ? 16 : 8
                let width = plane == 0 ? 32 : 16
                for row in 0 ..< height {
                    let words = UnsafeMutableRawPointer(base + row * Int(strides[plane])).assumingMemoryBound(to: UInt16.self)
                    words.initialize(repeating: plane == 0 ? 768 : 512, count: width)
                }
            }
            let small = try #require(scale.transfer(frame: frame.pointee)?.cvPixelBuffer)
            #expect(small.width == 16 && small.height == 8)
            let full = try #require(nativeSize.transfer(format: AV_PIX_FMT_YUV420P10LE, width: 32, height: 16, data: planes, linesize: strides))
            for buffer in [small, full] {
                #expect(CVPixelBufferGetPixelFormatType(buffer) == kCVPixelFormatType_420YpCbCr10BiPlanarVideoRange)
                try #require(CVPixelBufferLockBaseAddress(buffer, .readOnly) == kCVReturnSuccess)
                defer { CVPixelBufferUnlockBaseAddress(buffer, .readOnly) }
                let y = try #require(buffer.baseAddressOfPlane(at: 0))
                let uv = try #require(buffer.baseAddressOfPlane(at: 1))
                #expect(y.load(as: UInt16.self) == 768 << 6)
                #expect(uv.load(as: UInt16.self) == 512 << 6)
            }
        }
    }

    @Test func planeCountsIncludeReorderedRGBAndAlpha() {
        #expect(AV_PIX_FMT_GBRP.planeCount == 3)
        #expect(AV_PIX_FMT_YUVA420P.planeCount == 4)
        #expect(AV_PIX_FMT_PAL8.planeCount == 1)
        #expect(AV_PIX_FMT_BGRA.planeCount == 1)
        #expect(AV_PIX_FMT_NV12.planeCount == 2)
    }

    @Test(arguments: [false, true])
    func planar444AlphaConvertsAllFourComponents(sixteenBit: Bool) throws {
        let format = sixteenBit ? AV_PIX_FMT_YUVA444P16LE : AV_PIX_FMT_YUVA444P
        let scale = VideoSwresample(isDovi: false)
        let thumbnail = VideoSwresample(dstWidth: 16, dstHeight: 8, isDovi: false)
        defer {
            scale.shutdown()
            thumbnail.shutdown()
        }
        try withFrame(format: format) { frame in
            let planes = Array(tuple: frame.pointee.data)
            let strides = Array(tuple: frame.pointee.linesize)
            let samples: [UInt16] = [60, 100, 180, 130]
            for (plane, sample) in samples.enumerated() {
                let base = try #require(planes[plane])
                for row in 0 ..< Int(frame.pointee.height) {
                    let address = base + row * Int(strides[plane])
                    if sixteenBit {
                        UnsafeMutableRawPointer(address).assumingMemoryBound(to: UInt16.self)
                            .update(repeating: sample * 256, count: Int(frame.pointee.width))
                    } else {
                        address.update(repeating: UInt8(sample), count: Int(frame.pointee.width))
                    }
                }
            }
            for converter in [scale, thumbnail] {
                let buffer = try #require(converter.transfer(frame: frame.pointee)?.cvPixelBuffer)
                #expect(CVPixelBufferGetPixelFormatType(buffer) == kCVPixelFormatType_4444AYpCbCr16)
                try #require(CVPixelBufferLockBaseAddress(buffer, .readOnly) == kCVReturnSuccess)
                defer { CVPixelBufferUnlockBaseAddress(buffer, .readOnly) }
                let base = try #require(buffer.baseAddressOfPlane(at: 0))
                let last = (buffer.height - 1) * buffer.bytesPerRowOfPlane(at: 0) + (buffer.width - 1) * 8
                for offset in [0, last] {
                    let packed = base.advanced(by: offset).assumingMemoryBound(to: UInt16.self)
                    for (index, sample) in [samples[3], samples[0], samples[1], samples[2]].enumerated() {
                        #expect(abs(Int(packed[index]) - Int(sample) * 256) <= (sixteenBit ? 0 : 256))
                    }
                }
            }
        }
    }

    @Test func scalerReleasesOutputOnFormatChangeAndDestruction() throws {
        var scaler: VideoSwscale? = VideoSwscale()
        try withFrame(format: AV_PIX_FMT_GBRP) { input in
            func holdOutputBuffer() throws -> UnsafeMutablePointer<AVBufferRef> {
                let output = try #require(scaler?.transfer(avframe: input))
                try #require(output != input)
                let buffer = try #require(output.pointee.buf.0)
                return try #require(av_buffer_ref(buffer))
            }
            var first: UnsafeMutablePointer<AVBufferRef>? = try holdOutputBuffer()
            defer { av_buffer_unref(&first) }
            try withFrame(format: AV_PIX_FMT_GRAY8) { direct in
                #expect(scaler?.transfer(avframe: direct) == direct)
            }
            #expect(av_buffer_get_ref_count(first) == 1)

            var last: UnsafeMutablePointer<AVBufferRef>? = try holdOutputBuffer()
            defer { av_buffer_unref(&last) }
            scaler = nil
            #expect(av_buffer_get_ref_count(last) == 1)
        }
    }

    @Test func conversionRequiresCompleteRowsAndPalette() throws {
        let scale = VideoSwresample(dstFormat: AV_PIX_FMT_ARGB, isDovi: false)
        defer { scale.shutdown() }
        try withFrame(format: AV_PIX_FMT_PAL8) { frame in
            let data = Array(tuple: frame.pointee.data)
            var strides = Array(tuple: frame.pointee.linesize)
            #expect(scale.transfer(format: AV_PIX_FMT_PAL8, width: 32, height: 16, data: data, linesize: strides) != nil)
            strides[0] = 31
            #expect(scale.transfer(format: AV_PIX_FMT_PAL8, width: 32, height: 16, data: data, linesize: strides) == nil)
            strides[0] = 32
            #expect(scale.transfer(format: AV_PIX_FMT_PAL8, width: 32, height: 16, data: [data[0]], linesize: strides) == nil)
        }
    }

    @Test func filterGraphUsesBoundedSourceFrameRate() throws {
        let options = KSOptions()
        options.videoFilters = ["fps=source_fps"]
        for (fps, expected): (Float, Int32) in [
            (.nan, 24), (.infinity, 24), (-.infinity, 24), (.greatestFiniteMagnitude, 240),
            (.leastNonzeroMagnitude, 1), (0, 1), (-1, 1), (30, 30),
        ] {
            let filter = MEFilter(timebase: Timebase(num: 1, den: 1000), isAudio: false, nominalFrameRate: fps, options: options)
            var outputTimebase: Timebase?
            for pts: Int64 in [0, 1000] {
                try withFrame(format: AV_PIX_FMT_YUV420P) { frame in
                    frame.pointee.pts = pts
                    filter.filter(inputFrame: frame) { _, timebase in outputTimebase = timebase }
                }
            }
            #expect(outputTimebase?.num == 1)
            #expect(outputTimebase?.den == expected)
        }
    }

    @Test func bypassingFilterReleasesQueuedFramesBeforeReactivation() throws {
        let options = KSOptions()
        options.videoFilters = ["fps=25"]
        let filter = MEFilter(timebase: Timebase(num: 1, den: 25), isAudio: false, nominalFrameRate: 25, options: options)
        var timestamps: [Int64] = []
        try withFrame(format: AV_PIX_FMT_YUV420P) { frame in
            frame.pointee.pts = 0
            var probe = av_buffer_ref(frame.pointee.buf.0)
            defer { av_buffer_unref(&probe) }
            let ref = try #require(probe)
            filter.filter(inputFrame: frame) { output, _ in timestamps.append(output.pointee.pts) }
            #expect(timestamps.isEmpty)
            #expect(av_buffer_get_ref_count(ref) > 1)
            options.videoFilters = []
            try withFrame(format: AV_PIX_FMT_YUV420P) { bypass in
                bypass.pointee.pts = 1
                filter.filter(inputFrame: bypass) { output, _ in timestamps.append(output.pointee.pts) }
            }
            #expect(av_buffer_get_ref_count(ref) == 1)
        }
        options.videoFilters = ["fps=25"]
        for timestamp: Int64 in [2, 3] {
            try withFrame(format: AV_PIX_FMT_YUV420P) { frame in
                frame.pointee.pts = timestamp
                filter.filter(inputFrame: frame) { output, _ in timestamps.append(output.pointee.pts) }
            }
        }
        #expect(timestamps == [1, 2])
    }

    @Test func filterParametersCompareUnderlyingHardwarePoolIdentity() throws {
        var first = AVBufferSrcParameters()
        var other = AVBufferSrcParameters()
        defer {
            av_buffer_unref(&first.hw_frames_ctx)
            av_buffer_unref(&other.hw_frames_ctx)
        }
        first.hw_frames_ctx = av_buffer_alloc(1)
        let pool = try #require(first.hw_frames_ctx)
        #expect(first != other)
        other.hw_frames_ctx = av_buffer_ref(pool)
        #expect(first == other)
        av_buffer_unref(&other.hw_frames_ctx)
        other.hw_frames_ctx = av_buffer_alloc(1)
        #expect(first != other)
    }
}
