//
//  Resample.swift
//  KSPlayer-iOS
//
//  Created by kintan on 2020/1/27.
//

import AVFoundation
import CoreGraphics
import CoreMedia
import Libavcodec
import Libswresample
import Libswscale

protocol FrameTransfer {
    func transfer(avframe: UnsafeMutablePointer<AVFrame>) -> UnsafeMutablePointer<AVFrame>
    func shutdown()
}

protocol FrameChange {
    func change(avframe: UnsafeMutablePointer<AVFrame>, hasHDRVivid: Bool) throws -> MEFrame
    func shutdown()
}

class VideoSwscale: FrameTransfer {
    private var imgConvertCtx: OpaquePointer?
    private var format: AVPixelFormat = AV_PIX_FMT_NONE
    private var height: Int32 = 0
    private var width: Int32 = 0
    private var outFrame: UnsafeMutablePointer<AVFrame>?
    deinit { shutdown() }

    private func setup(format: AVPixelFormat, width: Int32, height: Int32, linesize _: Int32) {
        if self.format == format, self.width == width, self.height == height {
            return
        }
        self.format = format
        self.height = height
        self.width = width
        av_frame_free(&outFrame)
        if format.osType() != nil || format.isPlanar444Alpha {
            sws_freeContext(imgConvertCtx)
            imgConvertCtx = nil
        } else {
            let dstFormat = format.bestPixelFormat
            imgConvertCtx = sws_getCachedContext(imgConvertCtx, width, height, self.format, width, height, dstFormat, SWS_BICUBIC, nil, nil, nil)
            outFrame = av_frame_alloc()
            outFrame?.pointee.format = dstFormat.rawValue
            outFrame?.pointee.width = width
            outFrame?.pointee.height = height
        }
    }

    func transfer(avframe: UnsafeMutablePointer<AVFrame>) -> UnsafeMutablePointer<AVFrame> {
        setup(format: AVPixelFormat(rawValue: avframe.pointee.format), width: avframe.pointee.width, height: avframe.pointee.height, linesize: avframe.pointee.linesize.0)
        if let imgConvertCtx, let outFrame {
            sws_scale_frame(imgConvertCtx, outFrame, avframe)
            return outFrame
        }
        return avframe
    }

    func shutdown() {
        format = AV_PIX_FMT_NONE
        sws_freeContext(imgConvertCtx)
        imgConvertCtx = nil
        av_frame_free(&outFrame)
    }
}

class VideoSwresample: FrameChange {
    private let resourceLock = NSLock()
    private var isShutDown = false
    private var imgConvertCtx: OpaquePointer?
    private var format: AVPixelFormat = AV_PIX_FMT_NONE
    private var height: Int32 = 0
    private var width: Int32 = 0
    private var sourceStride = 0
    private var fullRange = false
    private var pool: CVPixelBufferPool?
    private var dstHeight: Int32?
    private var dstWidth: Int32?
    private let dstFormat: AVPixelFormat?
    private let fps: Float
    private let isDovi: Bool
    init(dstWidth: Int32? = nil, dstHeight: Int32? = nil, dstFormat: AVPixelFormat? = nil, fps: Float = 60, isDovi: Bool) {
        self.dstWidth = dstWidth
        self.dstHeight = dstHeight
        self.dstFormat = dstFormat
        self.fps = fps
        self.isDovi = isDovi
    }

    deinit { shutdown() }

    func change(avframe: UnsafeMutablePointer<AVFrame>, hasHDRVivid: Bool) -> MEFrame {
        resourceLock.lock()
        defer { resourceLock.unlock() }
        let frame = VideoVTBFrame(fps: fps, isDovi: isDovi)
        guard !isShutDown else { return frame }
        if avframe.pointee.format == AV_PIX_FMT_VIDEOTOOLBOX.rawValue {
            if let data = avframe.pointee.data.3 {
                let pixelBuffer = Unmanaged<CVPixelBuffer>.fromOpaque(data).takeUnretainedValue()
                // The VideoToolbox AVPixelFormat describes the wrapper, so
                // read the sample depth from the underlying Core Video format.
                pixelBuffer.applyHDRColorMetadata(from: avframe.pointee, bitDepth: pixelBuffer.bitDepth, hasHDRVivid: hasHDRVivid)
                frame.corePixelBuffer = pixelBuffer
            }
        } else {
            frame.corePixelBuffer = transferFrameLocked(avframe.pointee, hasHDRVivid: hasHDRVivid)
        }
        return frame
    }

    private func setup(format: AVPixelFormat, width: Int32, height: Int32, stride: Int, fullRange: Bool) {
        if self.format == format, self.width == width, self.height == height,
           self.sourceStride == stride, self.fullRange == fullRange
        {
            return
        }
        self.format = format
        self.height = height
        self.width = width
        self.sourceStride = stride
        self.fullRange = fullRange
        if let pool {
            CVPixelBufferPoolFlush(pool, .excessBuffers)
            self.pool = nil
        }

        let outputWidth = dstWidth ?? width
        let outputHeight = dstHeight ?? height
        let pixelFormatType: OSType
        if dstWidth == nil, dstHeight == nil, dstFormat == nil, !format.isBigEndianYCbCr, format.leftShift == 0,
           let osType = format.osType(fullRange: fullRange) {
            pixelFormatType = osType
            sws_freeContext(imgConvertCtx)
            imgConvertCtx = nil
        } else {
            let outputFormat = dstFormat ?? format.bestPixelFormat
            guard let osType = outputFormat.osType(fullRange: fullRange) else { return }
            pixelFormatType = osType
            imgConvertCtx = sws_getCachedContext(imgConvertCtx, width, height, format, outputWidth, outputHeight, outputFormat, SWS_FAST_BILINEAR, nil, nil, nil)
            guard imgConvertCtx != nil else { return }
        }
        pool = CVPixelBufferPool.create(width: outputWidth, height: outputHeight, pixelFormatType: pixelFormatType)
    }

    func transfer(frame: AVFrame, hasHDRVivid: Bool = false) -> PixelBufferProtocol? {
        resourceLock.withLock {
            guard !isShutDown else { return nil }
            return transferFrameLocked(frame, hasHDRVivid: hasHDRVivid)
        }
    }

    private func transferFrameLocked(_ frame: AVFrame, hasHDRVivid: Bool) -> PixelBufferProtocol? {
        let format = AVPixelFormat(rawValue: frame.format)
        let width = frame.width
        let height = frame.height
        guard width > 0, height > 0 else { return nil }
        let fullRange = format.isFullRange(frame.color_range)
        let needsConversion = dstWidth != nil || dstHeight != nil || dstFormat != nil
        if format.leftShift == 0 || needsConversion,
           let pbuf = transferLocked(format: format, width: width, height: height, data: Array(tuple: frame.data), linesize: Array(tuple: frame.linesize), fullRange: fullRange)
        {
            pbuf.aspectRatio = frame.sample_aspect_ratio.size
            if !pbuf.applyHDRColorMetadata(from: frame, bitDepth: format.bitDepth, hasHDRVivid: hasHDRVivid) {
                pbuf.yCbCrMatrix = frame.colorspace.ycbcrMatrix
                pbuf.colorPrimaries = frame.color_primaries.colorPrimaries
                pbuf.transferFunction = frame.color_trc.transferFunction
                if pbuf.transferFunction == kCVImageBufferTransferFunction_UseGamma {
                    let gamma = NSNumber(value: frame.color_trc == AVCOL_TRC_GAMMA22 ? 2.2 : 2.8)
                    CVBufferSetAttachment(pbuf, kCVImageBufferGammaLevelKey, gamma, .shouldPropagate)
                }
                pbuf.colorspace = KSOptions.colorSpace(ycbcrMatrix: pbuf.resolvedYCbCrMatrix, transferFunction: pbuf.transferFunction, colorPrimaries: pbuf.colorPrimaries)
            }
            if let chroma = frame.chroma_location.chroma {
                CVBufferSetAttachment(pbuf, kCVImageBufferChromaLocationTopFieldKey, chroma, .shouldPropagate)
            }
            return pbuf
        }

        guard !needsConversion, format.supportsMetalPlanes else { return nil }
        let pixelBuffer = PixelBuffer(frame: frame)
        pixelBuffer.applyHDRColorMetadata(from: frame, bitDepth: format.bitDepth, hasHDRVivid: hasHDRVivid)
        return pixelBuffer
    }

    func transfer(format: AVPixelFormat, width: Int32, height: Int32, data: [UnsafeMutablePointer<UInt8>?], linesize: [Int32], fullRange: Bool = false) -> CVPixelBuffer? {
        resourceLock.withLock {
            guard !isShutDown else { return nil }
            return transferLocked(format: format, width: width, height: height, data: data, linesize: linesize, fullRange: fullRange)
        }
    }

    private func transferLocked(format: AVPixelFormat, width: Int32, height: Int32, data: [UnsafeMutablePointer<UInt8>?], linesize: [Int32], fullRange: Bool) -> CVPixelBuffer? {
        let planeCount = Int(format.planeCount)
        guard width > 0, height > 0, planeCount > 0, data.count >= planeCount, linesize.count >= planeCount,
              (0 ..< planeCount).allSatisfy({ plane in
                  let rowBytes = av_image_get_linesize(format, width, Int32(plane))
                  return data[plane] != nil && rowBytes > 0 && abs(Int(linesize[plane])) >= Int(rowBytes)
              }),
              format != AV_PIX_FMT_PAL8 || (data.count > 1 && data[1] != nil)
        else { return nil }
        setup(format: format, width: width, height: height, stride: abs(Int(linesize[0])), fullRange: fullRange)
        guard let pool else { return nil }

        return autoreleasepool {
            var pbuf: CVPixelBuffer?
            let ret = CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, pool, &pbuf)
            guard let pbuf, ret == kCVReturnSuccess else { return nil }
            CVBufferRemoveAllAttachments(pbuf)
            CVBufferSetAttachment(pbuf, kCMFormatDescriptionExtension_FullRangeVideo, fullRange ? kCFBooleanTrue : kCFBooleanFalse, .shouldPropagate)
            let flags = CVPixelBufferLockFlags(rawValue: 0)
            guard CVPixelBufferLockBaseAddress(pbuf, flags) == kCVReturnSuccess else { return nil }
            defer { CVPixelBufferUnlockBaseAddress(pbuf, flags) }
            guard (0 ..< pbuf.planeCount).allSatisfy({
                pbuf.widthOfPlane(at: $0) > 0 && pbuf.heightOfPlane(at: $0) > 0
            }) else { return nil }

            if let imgConvertCtx {
                // libswscale uses four plane slots, including for packed pixel formats.
                let srcData = (0 ..< 4).map { $0 < data.count ? UnsafePointer(data[$0]) : nil }
                let srcStrides = (0 ..< 4).map { $0 < linesize.count ? linesize[$0] : 0 }
                let dstData = (0 ..< 4).map { i in
                    i < pbuf.planeCount ? pbuf.baseAddressOfPlane(at: i)?.assumingMemoryBound(to: UInt8.self) : nil
                }
                let dstStrides = (0 ..< 4).map { i in
                    i < pbuf.planeCount ? Int32(clamping: pbuf.bytesPerRowOfPlane(at: i)) : 0
                }
                guard sws_scale(imgConvertCtx, srcData, srcStrides, 0, height, dstData, dstStrides) > 0 else { return nil }
                if format.isPlanar444Alpha, CVPixelBufferGetPixelFormatType(pbuf) == kCVPixelFormatType_4444AYpCbCr16,
                   let alpha = data[3], let packed = dstData[0] {
                    // The bundled swscale writes opaque alpha for planar
                    // YUVA444 -> AYUV64. Restore source alpha in the first word
                    // of each packed pixel, sampling it at the output size.
                    let alphaStride = Int(linesize[3])
                    let packedStride = Int(dstStrides[0])
                    let outputWidth = pbuf.width
                    let outputHeight = pbuf.height
                    for y in 0 ..< outputHeight {
                        let source = alpha + (y * Int(height) / outputHeight) * alphaStride
                        let destination = UnsafeMutableRawPointer(packed + y * packedStride).assumingMemoryBound(to: UInt16.self)
                        for x in 0 ..< outputWidth {
                            let index = x * Int(width) / outputWidth
                            let value: UInt16
                            if format == AV_PIX_FMT_YUVA444P {
                                value = UInt16(source[index]) * 257
                            } else {
                                let sample = UnsafeRawPointer(source).loadUnaligned(fromByteOffset: index * 2, as: UInt16.self)
                                value = format == AV_PIX_FMT_YUVA444P16BE ? UInt16(bigEndian: sample) : UInt16(littleEndian: sample)
                            }
                            destination[4 * x] = value.littleEndian
                        }
                    }
                }
            } else {
                // Direct copy requires matching layouts, except for the
                // explicit U/V interleave used by bi-planar Core Video formats.
                guard pbuf.planeCount == planeCount || (pbuf.planeCount == 2 && planeCount == 3) else { return nil }
                for plane in 0 ..< pbuf.planeCount {
                    guard plane < planeCount, let source = data[plane], let destination = pbuf.baseAddressOfPlane(at: plane) else { return nil }
                    let srcStride = Int(linesize[plane])
                    let dstStride = pbuf.bytesPerRowOfPlane(at: plane)
                    let dimensions = format.planeDimensions(width: Int(width), height: Int(height), plane: plane)
                    guard dimensions.width <= pbuf.widthOfPlane(at: plane), dimensions.height <= pbuf.heightOfPlane(at: plane) else {
                        return nil
                    }
                    if pbuf.planeCount == 2, planeCount == 3, plane == 1 {
                        guard let sourceV = data[2] else { return nil }
                        let vStride = Int(linesize[2])
                        let bytesPerSample = format.bitDepth > 8 ? 2 : 1
                        let copyLength = min(dimensions.width * bytesPerSample, abs(srcStride), abs(vStride), dstStride / 2)
                        let chromaBytes = copyLength - copyLength % bytesPerSample
                        guard chromaBytes > 0 else { return nil }
                        for row in 0 ..< dimensions.height {
                            let dstRow = destination.advanced(by: row * dstStride)
                            let u = source.advanced(by: row * srcStride)
                            let v = sourceV.advanced(by: row * vStride)
                            for offset in stride(from: 0, to: chromaBytes, by: bytesPerSample) {
                                dstRow.advanced(by: 2 * offset).copyMemory(from: u.advanced(by: offset), byteCount: bytesPerSample)
                                dstRow.advanced(by: 2 * offset + bytesPerSample).copyMemory(from: v.advanced(by: offset), byteCount: bytesPerSample)
                            }
                        }
                    } else {
                        let rowBytes = Int(av_image_get_linesize(format, width, Int32(plane)))
                        let copyLength = min(rowBytes, abs(srcStride), dstStride)
                        guard copyLength > 0 else { return nil }
                        for row in 0 ..< dimensions.height {
                            destination.advanced(by: row * dstStride)
                                .copyMemory(from: source.advanced(by: row * srcStride), byteCount: copyLength)
                        }
                    }
                }
            }
            return pbuf
        }
    }

    func shutdown() {
        resourceLock.withLock {
            guard !isShutDown else { return }
            isShutDown = true
            sws_freeContext(imgConvertCtx)
            imgConvertCtx = nil
            if let pool {
                CVPixelBufferPoolFlush(pool, .excessBuffers)
                self.pool = nil
            }
        }
    }
}

private extension PixelBufferProtocol {
    @discardableResult
    func applyHDRColorMetadata(from frame: AVFrame, bitDepth: Int32, hasHDRVivid: Bool) -> Bool {
        let hlg = kCVImageBufferTransferFunction_ITU_R_2100_HLG
        let pq = kCVImageBufferTransferFunction_SMPTE_ST_2084_PQ
        let currentTransfer = transferFunction
        if currentTransfer == hlg || currentTransfer == pq {
            return true
        }
        let transfer = frame.color_trc.resolvedTransferFunction(
            primaries: frame.color_primaries, space: frame.colorspace, bitDepth: bitDepth, hasHDRVivid: hasHDRVivid
        )
        guard transfer == hlg || transfer == pq else { return false }

        transferFunction = transfer
        colorPrimaries = frame.color_primaries.colorPrimaries ?? colorPrimaries ?? kCVImageBufferColorPrimaries_ITU_R_2020
        yCbCrMatrix = frame.colorspace.ycbcrMatrix ?? resolvedYCbCrMatrix
        colorspace = KSOptions.colorSpace(ycbcrMatrix: resolvedYCbCrMatrix, transferFunction: transfer, colorPrimaries: colorPrimaries)
        return true
    }
}

extension FixedWidthInteger {
    func alignment(value: Self) -> Self? {
        guard self >= 0, value > 0 else { return nil }
        let remainder = self % value
        guard remainder != 0 else { return self }
        let (aligned, overflow) = addingReportingOverflow(value - remainder)
        return overflow ? nil : aligned
    }
}

typealias SwrContext = OpaquePointer

class AudioSwresample: FrameChange {
    private var swrContext: SwrContext?
    /// The asset track's descriptor owns the *output* configuration. A route or
    /// spatial-audio change rewrites it on a notification thread while this
    /// converter runs on the decode thread, so every read of the output config
    /// goes through `outputSnapshot()`.
    private let descriptor: AudioDescriptor
    /// The decoded frame's *input* configuration. Kept separate from
    /// `descriptor` so a frame whose layout differs from the container header
    /// never decouples this converter from later output changes.
    private var inputDescriptor: AudioDescriptor
    /// Owned deep copy of the output layout `swrContext` was configured with.
    /// `AVChannelLayout` must never be struct-assigned (see `ownedCopy()`), so
    /// this is allocated once here and released in `deinit`/`shutdown()`.
    private var outChannel: AVChannelLayout
    /// Output format `swrContext` was configured with. The frame allocation and
    /// `swr_convert` must both use exactly this value: re-reading the shared
    /// descriptor between them is the heap-overflow race this guards.
    private var outputFormat: AVAudioFormat?

    init(audioDescriptor: AudioDescriptor) {
        descriptor = audioDescriptor
        inputDescriptor = audioDescriptor
        outChannel = AVChannelLayout()
        var initialOutput = descriptor.outputSnapshot()
        defer { av_channel_layout_uninit(&initialOutput.outChannel) }
        _ = setup(input: inputDescriptor, output: initialOutput)
    }

    deinit {
        shutdown()
    }

    private func matchesConfiguredOutput(_ target: (outChannel: AVChannelLayout, audioFormat: AVAudioFormat)) -> Bool {
        guard let configuredFormat = outputFormat else { return false }
        return outChannel == target.outChannel
            && configuredFormat == target.audioFormat
            && configuredFormat.sampleFormat == target.audioFormat.sampleFormat
            && configuredFormat.isInterleaved == target.audioFormat.isInterleaved
            && configuredFormat.sampleRate == target.audioFormat.sampleRate
    }

    private func setup(input: AudioDescriptor, output: (outChannel: AVChannelLayout, audioFormat: AVAudioFormat)) -> Bool {
        guard (1 ... 64).contains(input.channel.nb_channels) else {
            shutdown()
            return false
        }
        var targetOut = output.outChannel
        let targetRate = output.audioFormat.sampleRate > 0
            ? Int32(output.audioFormat.sampleRate.rounded())
            : descriptor.outputSampleRate
        let allocResult = swr_alloc_set_opts2(&swrContext,
                                            &targetOut, output.audioFormat.sampleFormat, targetRate,
                                            &input.channel, input.sampleFormat, input.sourceSampleRate, 0, nil)
        guard allocResult >= 0, swrContext != nil else {
            shutdown()
            return false
        }
        let result = swr_init(swrContext)
        if result < 0 {
            shutdown()
            return false
        } else {
            // Replace the owned copy instead of struct-assigning it: the old one
            // may hold a CUSTOM map that would leak, and the new one must not
            // alias `output`'s storage (it is freed with the AVFrame).
            av_channel_layout_uninit(&outChannel)
            outChannel = output.outChannel.ownedCopy()
            outputFormat = output.audioFormat
            return true
        }
    }

    func change(avframe: UnsafeMutablePointer<AVFrame>, hasHDRVivid _: Bool) throws -> MEFrame {
        var currentOutput = descriptor.outputSnapshot()
        defer { av_channel_layout_uninit(&currentOutput.outChannel) }
        if swrContext == nil || !(inputDescriptor == avframe.pointee) || !matchesConfiguredOutput(currentOutput) {
            // AudioDescriptor(frame:) deep-copies the layout: the AVFrame's own
            // `ch_layout` is uninitialised by `av_frame_unref` right after this
            // call, which used to leave the input layout dangling.
            let newInput = AudioDescriptor(frame: avframe.pointee)
            if setup(input: newInput, output: currentOutput) {
                inputDescriptor = newInput
            } else {
                throw NSError(errorCode: .auidoSwrInit, userInfo: ["outChannel": currentOutput.outChannel.description, "inChannel": newInput.channel.description])
            }
        }
        guard let swrContext, let outputFormat else {
            throw NSError(errorCode: .auidoSwrInit, userInfo: ["outChannel": currentOutput.outChannel.description, "inChannel": inputDescriptor.channel.description])
        }
        let numberOfSamples = avframe.pointee.nb_samples
        let outSamples = swr_get_out_samples(swrContext, numberOfSamples)
        guard outSamples > 0 else {
            return AudioFrame(dataSize: 0, audioFormat: outputFormat)
        }
        // `outChannel`/`outputFormat` are the exact pair `swrContext` was
        // initialized with, so the plane allocation below always matches what
        // `swr_convert` writes.
        let channels = outChannel.nb_channels
        var linesize: Int32 = 0
        let bufferSize = av_samples_get_buffer_size(&linesize, channels, outSamples, outputFormat.sampleFormat, 1)
        guard bufferSize > 0, bufferSize <= AudioFrame.maxDataSize else {
            return AudioFrame(dataSize: 0, audioFormat: outputFormat)
        }
        let frame = AudioFrame(dataSize: Int(linesize), audioFormat: outputFormat)
        let outputPlanes = outputFormat.isInterleaved ? 1 : Int(channels)
        guard frame.dataSize > 0, frame.data.count == outputPlanes else { return frame }
        // `extended_data` covers every plane, including planar layouts with more than
        // AV_NUM_DATA_POINTERS (8) channels where `data` would be truncated.
        let inputPlanes = av_sample_fmt_is_planar(inputDescriptor.sampleFormat) != 0 ? inputDescriptor.sourceChannelCount : 1
        let converted: Int32
        if let extendedData = avframe.pointee.extended_data {
            converted = extendedData.withMemoryRebound(to: UnsafePointer<UInt8>?.self, capacity: inputPlanes) { inputPtr in
                swr_convert(swrContext, &frame.data, outSamples, inputPtr, numberOfSamples)
            }
        } else {
            guard inputPlanes <= 8 else { return frame }
            converted = withUnsafeMutablePointer(to: &avframe.pointee.data) { dataTuplePtr in
                dataTuplePtr.withMemoryRebound(to: UnsafePointer<UInt8>?.self, capacity: 8) { inputPtr in
                    swr_convert(swrContext, &frame.data, outSamples, inputPtr, numberOfSamples)
                }
            }
        }
        frame.numberOfSamples = converted > 0 ? UInt32(converted) : 0
        return frame
    }

    func shutdown() {
        swr_free(&swrContext)
        av_channel_layout_uninit(&outChannel)
        outputFormat = nil
    }
}

public class AudioDescriptor: Equatable {
    private static let defaultSampleRate: Int32 = 48_000
    /// Guards the mutable output configuration (`outChannel` and the format
    /// built from it). A route/spatial change rewrites both from a notification
    /// thread while the decode thread allocates output frames from them; they
    /// must always be observed as one consistent pair.
    private let outputLock = NSLock()
    // Keep the source rate available to FFmpeg and to track metadata.
    public var sampleRate: Int32 { sourceSampleRate }
    let sourceSampleRate: Int32
    let outputSampleRate: Int32
    private var storedAudioFormat: AVAudioFormat
    public var audioFormat: AVAudioFormat { outputLock.withLock { storedAudioFormat } }
    /// Owned deep copy of the source layout. Never struct-assigned: with
    /// `AV_CHANNEL_ORDER_CUSTOM` the union holds a heap `AVChannelCustom *map`
    /// that `av_channel_layout_uninit` frees, so a shallow copy aliases freed
    /// memory once the AVFrame/AVCodecParameters owning it is unref'd.
    fileprivate(set) var channel: AVChannelLayout
    fileprivate let sampleFormat: AVSampleFormat
    private var outChannel: AVChannelLayout

    /// Channel count declared by the container/codec, before the output is
    /// remapped. On macOS `outChannel` is always forced to stereo, so this is
    /// what telemetry and the track picker must report (BUG-158).
    public var sourceChannelCount: Int {
        channel.safeChannelCount
    }

    private convenience init() {
        self.init(sampleFormat: AV_SAMPLE_FMT_FLT, sampleRate: 48000, channel: AVChannelLayout.defaultValue)
    }

    convenience init(codecpar: AVCodecParameters) {
        self.init(sampleFormat: AVSampleFormat(rawValue: codecpar.format), sampleRate: codecpar.sample_rate, channel: codecpar.ch_layout)
    }

    convenience init(frame: AVFrame) {
        self.init(sampleFormat: AVSampleFormat(rawValue: frame.format), sampleRate: frame.sample_rate, channel: frame.ch_layout)
    }

    init(sampleFormat: AVSampleFormat, sampleRate: Int32, channel: AVChannelLayout) {
        // Deep copy *before* anything else can uninit the caller's layout: the
        // `channel` passed in here is usually `avframe.pointee.ch_layout`, which
        // `av_frame_unref` frees on the next line of the decode loop.
        self.channel = channel.ownedCopy()
        outChannel = channel.ownedCopy()
        sourceSampleRate = sampleRate > 0 ? sampleRate : Self.defaultSampleRate
        // AVAudioSourceNode and NewTimePitch require a supported PCM rate.
        outputSampleRate = (8_000 ... 384_000).contains(sourceSampleRate) ? sourceSampleRate : Self.defaultSampleRate
        self.sampleFormat = sampleFormat
        #if os(macOS)
        let channelCount = AVAudioChannelCount(2)
        #else
        let channelCount = KSOptions.outputNumberOfChannels(channelCount: AVAudioChannelCount(clamping: outChannel.safeChannelCount))
        #endif
        storedAudioFormat = AudioDescriptor.audioFormat(sampleFormat: sampleFormat, sampleRate: outputSampleRate, outChannel: &outChannel, channelCount: channelCount)
    }

    deinit {
        av_channel_layout_uninit(&channel)
        av_channel_layout_uninit(&outChannel)
    }

    /// A consistent copy of the output configuration. The caller owns the
    /// returned layout and must release it with `av_channel_layout_uninit`.
    func outputSnapshot() -> (outChannel: AVChannelLayout, audioFormat: AVAudioFormat) {
        outputLock.withLock { (outChannel.ownedCopy(), storedAudioFormat) }
    }

    public static func == (lhs: AudioDescriptor, rhs: AudioDescriptor) -> Bool {
        lhs.sampleFormat == rhs.sampleFormat && lhs.sourceSampleRate == rhs.sourceSampleRate && lhs.channel == rhs.channel
    }

    public static func == (lhs: AudioDescriptor, rhs: AVFrame) -> Bool {
        let sampleRate = rhs.sample_rate > 0 ? rhs.sample_rate : Self.defaultSampleRate
        return lhs.sampleFormat == AVSampleFormat(rawValue: rhs.format) && lhs.sourceSampleRate == sampleRate && lhs.channel == rhs.ch_layout
    }

    static func audioFormat(sampleFormat: AVSampleFormat, sampleRate: Int32, outChannel: inout AVChannelLayout, channelCount: AVAudioChannelCount) -> AVAudioFormat {
        let requested = max(0, Int(channelCount))
        if requested != outChannel.safeChannelCount {
            av_channel_layout_uninit(&outChannel)
            av_channel_layout_default(&outChannel, Int32(clamping: requested))
        }
        let layoutTag: AudioChannelLayoutTag
        if let tag = outChannel.layoutTag {
            layoutTag = tag
        } else {
            av_channel_layout_uninit(&outChannel)
            av_channel_layout_default(&outChannel, Int32(clamping: requested))
            if let tag = outChannel.layoutTag {
                layoutTag = tag
            } else {
                av_channel_layout_uninit(&outChannel)
                av_channel_layout_default(&outChannel, 2)
                // av_channel_layout_default(2) is stereo, a native mask that is
                // always in layoutMapTuple; falling back keeps a corrupt count
                // from trapping on the force-unwrap.
                layoutTag = outChannel.layoutTag ?? kAudioChannelLayoutTag_Stereo
            }
        }
        KSLog("[audio] out channelLayout: \(outChannel)")
        var commonFormat: AVAudioCommonFormat
        var interleaved: Bool
        switch sampleFormat {
        case AV_SAMPLE_FMT_S16:
            commonFormat = .pcmFormatInt16
            interleaved = true
        case AV_SAMPLE_FMT_S32:
            commonFormat = .pcmFormatInt32
            interleaved = true
        case AV_SAMPLE_FMT_FLT:
            commonFormat = .pcmFormatFloat32
            interleaved = true
        case AV_SAMPLE_FMT_DBL:
            commonFormat = .pcmFormatFloat64
            interleaved = true
        case AV_SAMPLE_FMT_S16P:
            commonFormat = .pcmFormatInt16
            interleaved = false
        case AV_SAMPLE_FMT_S32P:
            commonFormat = .pcmFormatInt32
            interleaved = false
        case AV_SAMPLE_FMT_FLTP:
            commonFormat = .pcmFormatFloat32
            interleaved = false
        case AV_SAMPLE_FMT_DBLP:
            commonFormat = .pcmFormatFloat64
            interleaved = false
        default:
            commonFormat = .pcmFormatFloat32
            interleaved = false
        }
        interleaved = KSOptions.audioPlayerType == AudioRendererPlayer.self
        if !(KSOptions.audioPlayerType == AudioRendererPlayer.self || KSOptions.audioPlayerType == AudioUnitPlayer.self) {
            commonFormat = .pcmFormatFloat32
        }
        let layout: AVAudioChannelLayout
        if let requestedLayout = AVAudioChannelLayout(layoutTag: layoutTag) {
            layout = requestedLayout
        } else {
            av_channel_layout_uninit(&outChannel)
            av_channel_layout_default(&outChannel, 2)
            layout = AVAudioChannelLayout(layoutTag: kAudioChannelLayoutTag_Stereo)!
        }
        return AVAudioFormat(commonFormat: commonFormat, sampleRate: Double(sampleRate), interleaved: interleaved, channelLayout: layout)
    }

    public func updateAudioFormat() {
        #if os(macOS)
        let channelCount = AVAudioChannelCount(2)
        #else
        let channelCount = KSOptions.outputNumberOfChannels(channelCount: AVAudioChannelCount(clamping: channel.safeChannelCount))
        #endif
        outputLock.withLock {
            storedAudioFormat = AudioDescriptor.audioFormat(sampleFormat: sampleFormat, sampleRate: outputSampleRate, outChannel: &outChannel, channelCount: channelCount)
        }
    }

    /// Reconfigures the output layout in one locked step, the way a route or
    /// spatial-audio change rewrites it. Exposed for the concurrency regression
    /// test so it can alternate layouts while the decode thread resamples.
    func setOutputChannelCountForTesting(_ channelCount: AVAudioChannelCount) {
        outputLock.withLock {
            storedAudioFormat = AudioDescriptor.audioFormat(sampleFormat: sampleFormat, sampleRate: outputSampleRate, outChannel: &outChannel, channelCount: channelCount)
        }
    }

    /// Rewrites `storedAudioFormat` under `outputLock` without touching global
    /// `KSOptions.audioPlayerType`, so tests can verify same-channel format switches
    /// (e.g. interleaved S16 -> planar Float32) safely under parallel execution.
    func setOutputFormatForTesting(_ audioFormat: AVAudioFormat) {
        outputLock.withLock {
            storedAudioFormat = audioFormat
        }
    }
}
