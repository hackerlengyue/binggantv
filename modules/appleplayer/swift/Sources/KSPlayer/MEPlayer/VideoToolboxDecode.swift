//
//  VideoToolboxDecode.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/10.
//

import FFmpegKit
import Libavformat
#if canImport(VideoToolbox)
import VideoToolbox

class VideoToolboxDecode: DecodeProtocol {
    // The track serializes decoder calls with decoderLock. VideoToolbox callbacks
    // only use stateLock, so waiting for them never requires acquiring decoderLock.
    private var session: DecompressionSession?
    private let wakeFrameProducers: () -> Void
    private let stateLock = NSLock()
    private var startTime = Int64(0)
    private var lastPosition = Int64(0)
    private var generation = UInt64(0)
    private var pendingError: OSStatus?
    /// Set by `shutdown()`; a later `decodeFrame` never touches the invalidated session.
    private var isShutDown = false
    let isHardwareDecoding: Bool

    init(session: DecompressionSession, wakeFrameProducers: @escaping () -> Void) {
        self.session = session
        isHardwareDecoding = session.isHardwareDecoding
        self.wakeFrameProducers = wakeFrameProducers
    }

    deinit {
        // The output callback temporarily retains this decoder. If it releases
        // the last reference, teardown must not wait on that same callback.
        shutdown(waitForFrames: false)
    }

    func decodeFrame(from packet: Packet, completionHandler: @escaping (Result<MEFrame, Error>) -> Void) {
        decodeFrameWithValidity(from: packet) { result, isCurrent in
            if isCurrent() {
                completionHandler(result)
            }
        }
    }

    func decodeFrameWithValidity(from packet: Packet, completionHandler: @escaping (Result<MEFrame, Error>, () -> Bool) -> Void) {
        guard let corePacket = packet.corePacket?.pointee, let data = corePacket.data else { return }
        let isKeyFrame = packet.isKeyFrame
        do {
            let (liveSession, generation, recoveryError) = stateLock.withLock {
                (isShutDown ? nil : session, self.generation, pendingError)
            }
            guard let session = liveSession else { return }
            if let recoveryError {
                // The replacement decoder has no reference pictures. Hand
                // recovery to the track when it has a keyframe to retry.
                guard isKeyFrame else { return }
                throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: recoveryError)
            }

            let sampleBuffer = try session.formatDescription.getSampleBuffer(isConvertNALSize: session.assetTrack.isConvertNALSize, data: data, size: Int(corePacket.size))
            let fps = session.assetTrack.nominalFrameRate
            let isDovi = session.assetTrack.dovi != nil
            let timebase = session.assetTrack.timebase
            var flagOut = VTDecodeInfoFlags()
            let timestamp = packet.timestamp
            let position = packet.position
            let duration = corePacket.duration
            let size = corePacket.size
            let isDiscontinuity = isKeyFrame && corePacket.flags & AV_PKT_FLAG_DISCARD != 0
            let status = VTDecompressionSessionDecodeFrame(session.decompressionSession, sampleBuffer: sampleBuffer, flags: ._EnableAsynchronousDecompression, infoFlagsOut: &flagOut) { [weak self] status, infoFlags, imageBuffer, _, _ in
                guard let self else { return }
                if status != noErr {
                    if Self.requiresRecovery(status) {
                        // Deliver recovery on the packet-decoding thread, where
                        // replacing the decoder can safely invalidate this session.
                        self.recordFailure(status, generation: generation)
                    }
                    return
                }
                guard !infoFlags.contains(.frameDropped), let imageBuffer,
                      let presentationTimestamp = self.stateLock.withLock({ () -> Int64? in
                          guard !self.isShutDown, self.generation == generation else { return nil }
                          if isDiscontinuity, timestamp != Int64.min, self.lastPosition > 0 {
                              self.startTime = self.lastPosition &- timestamp
                          }
                          let adjusted = timestamp == Int64.min ? self.lastPosition : self.startTime &+ timestamp
                          self.lastPosition = max(self.lastPosition, adjusted &+ max(0, duration))
                          return adjusted
                      })
                else { return }

                let frame = VideoVTBFrame(fps: fps, isDovi: isDovi)
                frame.corePixelBuffer = imageBuffer
                frame.timebase = timebase
                frame.position = position
                frame.timestamp = presentationTimestamp
                frame.duration = duration
                frame.size = size
                completionHandler(.success(frame)) {
                    self.stateLock.withLock { !self.isShutDown && self.generation == generation }
                }
            }
            if Self.requiresRecovery(status) {
                if isKeyFrame {
                    throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: status)
                }
                recordFailure(status, generation: generation)
            }
        } catch {
            completionHandler(.failure(error)) { true }
        }
    }

    private static func requiresRecovery(_ status: OSStatus) -> Bool {
        status == kVTInvalidSessionErr || status == kVTVideoDecoderMalfunctionErr || status == kVTVideoDecoderBadDataErr
    }

    private func recordFailure(_ status: OSStatus, generation: UInt64) {
        stateLock.withLock {
            guard self.generation == generation, !isShutDown, pendingError == nil else { return }
            pendingError = status
        }
    }

    // Called under the track's decoder lock before submitting the new packet.
    func retireIfFormatChanged(packet: Packet) -> Bool {
        guard let core = packet.corePacket, let session = stateLock.withLock({ self.session }),
              session.configurationChanged(in: core) else { return false }
        VTDecompressionSessionWaitForAsynchronousFrames(session.decompressionSession)
        shutdown()
        return true
    }

    func doFlushCodec() {
        let session = stateLock.withLock {
            guard !isShutDown else { return nil as DecompressionSession? }
            generation &+= 1
            pendingError = nil
            lastPosition = 0
            startTime = 0
            return self.session
        }
        guard let session else { return }
        wakeFrameProducers()
        VTDecompressionSessionWaitForAsynchronousFrames(session.decompressionSession)
    }

    // EOF keeps the current generation valid so delayed output can still
    // reach the render queue before the track finishes and retires the decoder.
    func drain() {
        guard let session = stateLock.withLock({ self.session }) else { return }
        VTDecompressionSessionWaitForAsynchronousFrames(session.decompressionSession)
    }

    func shutdown() {
        shutdown(waitForFrames: true)
    }

    private func shutdown(waitForFrames: Bool) {
        // Drop our reference to the session under the lock first so no other caller can
        // pick it up, then invalidate the retired one outside of the lock.
        let retired: DecompressionSession? = stateLock.withLock {
            guard !isShutDown else { return nil }
            generation &+= 1
            isShutDown = true
            pendingError = nil
            let current = session
            session = nil
            return current
        }
        guard let retired else { return }
        wakeFrameProducers()
        let invalidate = {
            VTDecompressionSessionWaitForAsynchronousFrames(retired.decompressionSession)
            VTDecompressionSessionInvalidate(retired.decompressionSession)
        }
        if waitForFrames {
            invalidate()
        } else {
            DispatchQueue.global().async { invalidate() }
        }
    }

    func decode() {
        doFlushCodec()
    }
}

class DecompressionSession {
    fileprivate let formatDescription: CMFormatDescription
    fileprivate let decompressionSession: VTDecompressionSession
    fileprivate let assetTrack: FFmpegAssetTrack
    private let nalLengthSize: Int
    private let parameterSets: [Data]
    let isHardwareDecoding: Bool
    init?(assetTrack: FFmpegAssetTrack, options: KSOptions) {
        self.assetTrack = assetTrack
        guard let pixelFormatType = assetTrack.pixelFormatType, let formatDescription = assetTrack.formatDescription else {
            return nil
        }
        self.formatDescription = formatDescription
        if formatDescription.mediaSubType == .h264 || formatDescription.mediaSubType == .hevc {
            nalLengthSize = assetTrack.isConvertNALSize ? 3 : formatDescription.nalUnitHeaderLength ?? 0
            parameterSets = Array(formatDescription.parameterSets)
        } else {
            nalLengthSize = 0
            parameterSets = []
        }
        #if os(macOS)
        VTRegisterProfessionalVideoWorkflowVideoDecoders()
        if #available(macOS 11.0, *) {
            VTRegisterSupplementalVideoDecoderIfAvailable(formatDescription.mediaSubType.rawValue)
        }
        #endif
//        VTDecompressionSessionCanAcceptFormatDescription(<#T##session: VTDecompressionSession##VTDecompressionSession#>, formatDescription: <#T##CMFormatDescription#>)
        let attributes: NSMutableDictionary = [
            kCVPixelBufferPixelFormatTypeKey: pixelFormatType,
            kCVPixelBufferMetalCompatibilityKey: true,
            kCVPixelBufferWidthKey: assetTrack.codecpar.pointee.width,
            kCVPixelBufferHeightKey: assetTrack.codecpar.pointee.height,
            kCVPixelBufferIOSurfacePropertiesKey: NSDictionary(),
        ]
        var session: VTDecompressionSession?
        // swiftlint:disable line_length
        let status = VTDecompressionSessionCreate(allocator: kCFAllocatorDefault, formatDescription: formatDescription, decoderSpecification: CMFormatDescriptionGetExtensions(formatDescription), imageBufferAttributes: attributes, outputCallback: nil, decompressionSessionOut: &session)
        // swiftlint:enable line_length
        guard status == noErr, let decompressionSession = session else {
            return nil
        }
        if #available(iOS 14.0, tvOS 14.0, macOS 11.0, *) {
            VTSessionSetProperty(decompressionSession, key: kVTDecompressionPropertyKey_PropagatePerFrameHDRDisplayMetadata,
                                 value: kCFBooleanTrue)
        }
        if let destinationDynamicRange = options.availableDynamicRange(nil) {
            let pixelTransferProperties = [kVTPixelTransferPropertyKey_DestinationColorPrimaries: destinationDynamicRange.colorPrimaries,
                                           kVTPixelTransferPropertyKey_DestinationTransferFunction: destinationDynamicRange.transferFunction,
                                           kVTPixelTransferPropertyKey_DestinationYCbCrMatrix: destinationDynamicRange.yCbCrMatrix]
            VTSessionSetProperty(decompressionSession,
                                 key: kVTDecompressionPropertyKey_PixelTransferProperties,
                                 value: pixelTransferProperties as CFDictionary)
        }
        self.decompressionSession = decompressionSession
        #if os(macOS)
        var usingHardware: Unmanaged<CFBoolean>?
        VTSessionCopyProperty(decompressionSession, key: kVTDecompressionPropertyKey_UsingHardwareAcceleratedVideoDecoder,
                              allocator: kCFAllocatorDefault, valueOut: &usingHardware)
        isHardwareDecoding = usingHardware.map { CFBooleanGetValue($0.takeRetainedValue()) } ?? false
        #else
        isHardwareDecoding = true
        #endif
    }

    fileprivate func configurationChanged(in packet: UnsafeMutablePointer<AVPacket>) -> Bool {
        var extraSize = 0
        if av_packet_get_side_data(packet, AV_PKT_DATA_NEW_EXTRADATA, &extraSize) != nil, extraSize > 0 {
            return true
        }
        guard (1 ... 4).contains(nalLengthSize), let data = packet.pointee.data else { return false }
        let size = Int(packet.pointee.size)
        let hevc = formatDescription.mediaSubType == .hevc
        var offset = 0
        while size - offset >= nalLengthSize {
            var length = 0
            for _ in 0 ..< nalLengthSize {
                length = (length << 8) | Int(data[offset])
                offset += 1
            }
            guard length > 0, length <= size - offset else { break }
            let type = hevc ? (data[offset] >> 1) & 0x3f : data[offset] & 0x1f
            if hevc ? (32 ... 34).contains(type) : (7 ... 8).contains(type) {
                let nal = UnsafeBufferPointer(start: data + offset, count: length)
                if !parameterSets.contains(where: { $0.elementsEqual(nal) }) {
                    return true
                }
            }
            offset += length
        }
        return false
    }
}
#endif

extension CMFormatDescription {
    fileprivate func getSampleBuffer(isConvertNALSize: Bool, data: UnsafeMutablePointer<UInt8>, size: Int) throws -> CMSampleBuffer {
        guard size > 0 else {
            throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: kVTVideoDecoderBadDataErr)
        }
        guard isConvertNALSize else {
            return try createSampleBuffer(data: data, size: size)
        }

        var ioContext: UnsafeMutablePointer<AVIOContext>?
        let status = avio_open_dyn_buf(&ioContext)
        guard status == 0, let ioContext else {
            throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: status)
        }
        var demuxBuffer: UnsafeMutablePointer<UInt8>?
        var closed = false
        defer {
            if !closed {
                _ = avio_close_dyn_buf(ioContext, &demuxBuffer)
            }
            av_free(demuxBuffer)
        }

        let end = data + size
        var nalStart = data
        while nalStart < end {
            guard end - nalStart >= 3 else {
                throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: kVTVideoDecoderBadDataErr)
            }
            let nalSize = Int(nalStart[0]) << 16 | Int(nalStart[1]) << 8 | Int(nalStart[2])
            nalStart += 3
            guard nalSize > 0, nalSize <= end - nalStart else {
                throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: kVTVideoDecoderBadDataErr)
            }
            avio_wb32(ioContext, UInt32(nalSize))
            avio_write(ioContext, nalStart, Int32(nalSize))
            nalStart += nalSize
        }
        let demuxSize = avio_close_dyn_buf(ioContext, &demuxBuffer)
        closed = true
        guard demuxSize > 0, let demuxBuffer else {
            throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: kVTVideoDecoderBadDataErr)
        }
        return try createSampleBuffer(data: demuxBuffer, size: Int(demuxSize))
    }

    private func createSampleBuffer(data: UnsafePointer<UInt8>, size: Int) throws -> CMSampleBuffer {
        var blockBuffer: CMBlockBuffer?
        var status = CMBlockBufferCreateWithMemoryBlock(
            allocator: kCFAllocatorDefault, memoryBlock: nil, blockLength: size,
            blockAllocator: kCFAllocatorDefault, customBlockSource: nil, offsetToData: 0,
            dataLength: size, flags: kCMBlockBufferAssureMemoryNowFlag, blockBufferOut: &blockBuffer
        )
        guard status == noErr, let blockBuffer else {
            throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: status)
        }
        status = CMBlockBufferReplaceDataBytes(with: data, blockBuffer: blockBuffer, offsetIntoDestination: 0, dataLength: size)
        guard status == noErr else {
            throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: status)
        }

        var sampleBuffer: CMSampleBuffer?
        status = CMSampleBufferCreate(
            allocator: kCFAllocatorDefault, dataBuffer: blockBuffer, dataReady: true,
            makeDataReadyCallback: nil, refcon: nil, formatDescription: self, sampleCount: 1,
            sampleTimingEntryCount: 0, sampleTimingArray: nil, sampleSizeEntryCount: 0,
            sampleSizeArray: nil, sampleBufferOut: &sampleBuffer
        )
        guard status == noErr, let sampleBuffer else {
            throw NSError(errorCode: .codecVideoReceiveFrame, avErrorCode: status)
        }
        return sampleBuffer
    }
}

extension CMVideoCodecType {
    var avc: String {
        switch self {
        case kCMVideoCodecType_MPEG4Video:
            return "esds"
        case kCMVideoCodecType_H264:
            return "avcC"
        case kCMVideoCodecType_HEVC:
            return "hvcC"
        case kCMVideoCodecType_VP9:
            return "vpcC"
        case kCMVideoCodecType_AV1:
            return "av1C"
        default: return "avcC"
        }
    }
}
