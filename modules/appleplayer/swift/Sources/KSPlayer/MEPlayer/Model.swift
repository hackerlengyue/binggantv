//
//  Model.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//

import AVFoundation
import CoreMedia
import Libavcodec
#if canImport(UIKit)
import UIKit
#endif

// MARK: enum

enum MESourceState {
    case idle
    case opening
    case opened
    case reading
    case seeking
    case paused
    case finished
    case closed
    case failed
}

// MARK: delegate

public protocol OutputRenderSourceDelegate: AnyObject {
    func getVideoOutputRender(force: Bool) -> VideoVTBFrame?
    func getAudioOutputRender() -> AudioFrame?
    func setAudio(time: CMTime, position: Int64)
    func setVideo(time: CMTime, position: Int64)
}

protocol CodecCapacityDelegate: AnyObject {
    func codecDidFinished(track: some CapacityProtocol)
}

protocol MEPlayerDelegate: AnyObject {
    func sourceDidChange(_ item: MEPlayerItem, loadingState: LoadingState)
    func sourceDidOpened(_ item: MEPlayerItem)
    func sourceDidFailed(_ item: MEPlayerItem, error: NSError)
    func sourceDidFinished(_ item: MEPlayerItem)
    func sourceDidChange(oldBitRate: Int64, newBitrate: Int64)
    @MainActor func hasPendingVideoFrame(for item: MEPlayerItem) -> Bool
}

extension MEPlayerDelegate {
    @MainActor func hasPendingVideoFrame(for _: MEPlayerItem) -> Bool { false }
}

// MARK: protocol

public protocol ObjectQueueItem {
    var timebase: Timebase { get }
    var timestamp: Int64 { get set }
    var duration: Int64 { get set }
    // byte position
    var position: Int64 { get set }
    var size: Int32 { get set }
}

extension ObjectQueueItem {
    var seconds: TimeInterval { cmtime.seconds }
    var cmtime: CMTime { timebase.cmtime(for: timestamp) }
}

public protocol FrameOutput: AnyObject {
    var renderSource: OutputRenderSourceDelegate? { get set }
    func pause()
    func flush()
    func play()
}

protocol MEFrame: ObjectQueueItem {
    var timebase: Timebase { get set }
}

// Raw timestamps are used for decode, seek trimming and queue ordering.
protocol PlaybackFrame: AnyObject, MEFrame {
    var presentationOffset: CMTime { get set }
}

extension PlaybackFrame {
    var presentationTime: CMTime { presentationTime(for: timestamp) }

    func presentationTime(for timestamp: Int64) -> CMTime {
        let time = timebase.cmtime(for: timestamp)
        return presentationOffset == .zero ? time : time + presentationOffset
    }
}

// MARK: model

// for MEPlayer
public extension KSOptions {
    /// 开启VR模式的陀飞轮
    static var enableSensor = true
    static var stackSize = 65536
    static var isClearVideoWhereReplace = true
    static var audioPlayerType: AudioOutput.Type = AudioEnginePlayer.self
    static var videoPlayerType: (VideoOutput & UIView).Type = MetalPlayView.self
    static var yadifMode = 1
    static var deInterlaceAddIdet = false
    static func colorSpace(ycbcrMatrix: CFString?, transferFunction: CFString?, colorPrimaries: CFString? = nil) -> CGColorSpace? {
        let isP3 = colorPrimaries == kCVImageBufferColorPrimaries_P3_D65 ||
            colorPrimaries == kCVImageBufferColorPrimaries_DCI_P3
        if transferFunction == kCVImageBufferTransferFunction_SMPTE_ST_2084_PQ {
            return CGColorSpace(name: isP3 ? CGColorSpace.displayP3_PQ : CGColorSpace.itur_2100_PQ)
        }
        if transferFunction == kCVImageBufferTransferFunction_ITU_R_2100_HLG {
            if #available(macOS 11.0, iOS 14.0, tvOS 14.0, *) {
                return CGColorSpace(name: isP3 ? CGColorSpace.displayP3_HLG : CGColorSpace.itur_2100_HLG)
            }
            return CGColorSpace(name: CGColorSpace.itur_2020)
        }
        if isP3 {
            return CGColorSpace(name: CGColorSpace.displayP3)
        }
        if colorPrimaries == kCVImageBufferColorPrimaries_ITU_R_2020 || ycbcrMatrix == kCVImageBufferYCbCrMatrix_ITU_R_2020 {
            return CGColorSpace(name: CGColorSpace.itur_2020)
        }
        if colorPrimaries == kCVImageBufferColorPrimaries_ITU_R_709_2 || ycbcrMatrix == kCVImageBufferYCbCrMatrix_ITU_R_709_2 {
            return CGColorSpace(name: CGColorSpace.itur_709)
        }
        return CGColorSpace(name: CGColorSpace.sRGB)
    }

    static func colorSpace(colorPrimaries: CFString?) -> CGColorSpace? {
        colorSpace(ycbcrMatrix: nil, transferFunction: nil, colorPrimaries: colorPrimaries)
    }

    private static let planar8BitFormats: [MTLPixelFormat] = [.r8Unorm, .r8Unorm, .r8Unorm]
    private static let planar16BitFormats: [MTLPixelFormat] = [.r16Unorm, .r16Unorm, .r16Unorm]
    private static let biplanar8BitFormats: [MTLPixelFormat] = [.r8Unorm, .rg8Unorm]
    private static let biplanar16BitFormats: [MTLPixelFormat] = [.r16Unorm, .rg16Unorm]

    static func pixelFormat(planeCount: Int, bitDepth: Int32) -> [MTLPixelFormat] {
        switch planeCount {
        case 3:
            return bitDepth > 8 ? planar16BitFormats : planar8BitFormats
        case 2:
            return bitDepth > 8 ? biplanar16BitFormats : biplanar8BitFormats
        default:
            return [colorPixelFormat(bitDepth: bitDepth)]
        }
    }

    static func colorPixelFormat(bitDepth: Int32) -> MTLPixelFormat {
        if bitDepth > 10 {
            return .rgba16Float
        } else if bitDepth > 8 {
            return .bgr10a2Unorm
        } else {
            return .bgra8Unorm
        }
    }
}

enum MECodecState {
    case idle
    case decoding
    case flush
    case closed
    case failed
    case finished
}

public struct Timebase {
    static let defaultValue = Timebase(num: 1, den: 1)
    public let num: Int32
    public let den: Int32
    func getPosition(from seconds: TimeInterval) -> Int64 {
        guard num != 0 else { return 0 }
        return clampToInt64(seconds * TimeInterval(den) / TimeInterval(num))
    }

    func cmtime(for timestamp: Int64) -> CMTime {
        guard timestamp != Int64.min else { return .invalid }
        let (value, overflow) = timestamp.multipliedReportingOverflow(by: Int64(num))
        guard !overflow else { return .invalid }
        return CMTime(value: value, timescale: den)
    }
}

extension Timebase {
    public var rational: AVRational { AVRational(num: num, den: den) }

    init(_ rational: AVRational) {
        num = rational.num
        den = rational.den
    }
}

final class Packet: ObjectQueueItem {
    var presentationOffset = CMTime.zero
    /// The HLS presentation timeline anchored a discontinuity at this packet,
    /// so the decode track must drain its old epoch before decoding it.
    var startsTimestampDiscontinuity = false
    /// Monotonic timeline epoch stamped when a packet is demuxed (and inherited
    /// by in-band CEA-608 caption packets extracted from its decoded video
    /// frame). Tracks drop packets whose epoch predates their latest seek or
    /// loop flush so stale in-flight captions cannot contaminate a flushed codec.
    var timelineEpoch: UInt64?
    var duration: Int64 = 0
    var timestamp: Int64 = 0
    var position: Int64 = 0
    var size: Int32 = 0
    private(set) var corePacket = av_packet_alloc()
    var timebase: Timebase {
        assetTrack.timebase
    }

    var isKeyFrame: Bool {
        if let corePacket {
            return corePacket.pointee.flags & AV_PKT_FLAG_KEY == AV_PKT_FLAG_KEY
        } else {
            return false
        }
    }

    var assetTrack: FFmpegAssetTrack! {
        didSet {
            guard let packet = corePacket?.pointee else {
                return
            }
            timestamp = packet.pts == Int64.min ? packet.dts : packet.pts
            position = packet.pos
            duration = packet.duration
            size = packet.size
        }
    }

    deinit {
        av_packet_unref(corePacket)
        av_packet_free(&corePacket)
    }
}

final class SubtitleFrame: MEFrame {
    var timestamp: Int64 = 0
    var timebase: Timebase
    var duration: Int64 = 0
    var position: Int64 = 0
    var size: Int32 = 0
    let part: SubtitlePart
    init(part: SubtitlePart, timebase: Timebase) {
        self.part = part
        self.timebase = timebase
    }
}

public final class AudioFrame: PlaybackFrame {
    var presentationOffset = CMTime.zero
    /// Maximum payload across all planes. The renderer typically merges about
    /// 50 ms of audio per call, or about 300 KiB at 192 kHz with 8 float channels.
    public static let maxDataSize = 8 << 20

    public let dataSize: Int
    public let audioFormat: AVAudioFormat
    public let sampleRate: Double
    public let channelCount: AVAudioChannelCount
    public let commonFormat: AVAudioCommonFormat
    public let isInterleaved: Bool
    public internal(set) var timebase = Timebase.defaultValue
    public var timestamp: Int64 = 0
    public var duration: Int64 = 0
    public var position: Int64 = 0
    public var size: Int32 = 0
    public var data: [UnsafeMutablePointer<UInt8>?]
    public var numberOfSamples: UInt32 = 0

    func timestamp(afterReading samples: UInt32) -> Int64? {
        guard numberOfSamples > 0, samples <= numberOfSamples else { return nil }
        // The quotient fits in Int64 because samples <= numberOfSamples.
        let scaled = duration.multipliedFullWidth(by: Int64(samples))
        let offset = Int64(numberOfSamples).dividingFullWidth(scaled).quotient
        return addClamped(timestamp, offset)
    }
    public init(dataSize: Int, audioFormat: AVAudioFormat) {
        self.audioFormat = audioFormat
        sampleRate = audioFormat.sampleRate
        channelCount = audioFormat.channelCount
        commonFormat = audioFormat.commonFormat
        isInterleaved = audioFormat.isInterleaved
        let planeCount = isInterleaved ? 1 : Int(channelCount)
        let clamped = AudioFrame.clampedDataSize(dataSize, planeCount: planeCount)
        self.dataSize = clamped
        data = clamped == 0 ? [] : (0 ..< planeCount).map { _ in
            UnsafeMutablePointer<UInt8>.allocate(capacity: clamped)
        }
    }

    static func clampedDataSize(_ dataSize: Int, planeCount: Int) -> Int {
        guard dataSize > 0, planeCount > 0, dataSize <= maxDataSize / planeCount else { return 0 }
        return dataSize
    }

    private var bytesPerSampleFrame: Int { Int(audioFormat.streamDescription.pointee.mBytesPerFrame) }

    private var sampleByteCount: Int? {
        let sampleSize = bytesPerSampleFrame
        let sampleCount = Int(numberOfSamples)
        let planeCount = isInterleaved ? 1 : Int(channelCount)
        guard sampleSize > 0, sampleCount > 0, sampleCount <= dataSize / sampleSize,
              data.count == planeCount, data.allSatisfy({ $0 != nil })
        else { return nil }
        return sampleCount * sampleSize
    }

    /// Keeps the first sample whose presentation timestamp reaches the seek target.
    /// The renderers all read from the beginning of each plane, so move the PCM
    /// samples and update the timing together before publishing the frame.
    func trimSamples(before target: TimeInterval) -> Bool {
        let start = cmtime
        guard let byteCount = sampleByteCount, start.isNumeric, target.isFinite,
              let sampleScale = Int32(exactly: sampleRate), sampleScale > 0 else { return false }
        if start.seconds >= target { return true }

        // Compare PTS at PCM resolution, independent of the packet duration
        // and its rounding in the container's timebase.
        var first = UInt32(1)
        var last = numberOfSamples
        while first < last {
            let sample = first + (last - first) / 2
            let time = start + CMTime(value: Int64(sample), timescale: sampleScale)
            if time.seconds < target {
                first = sample + 1
            } else {
                last = sample
            }
        }
        guard first < numberOfSamples else { return false }
        let newStart = start + CMTime(value: Int64(first), timescale: sampleScale)
        let remaining = numberOfSamples - first
        let newDuration = CMTimeConvertScale(CMTime(value: Int64(remaining), timescale: sampleScale),
                                             timescale: newStart.timescale, method: .default)
        guard newStart.isNumeric, newDuration.isNumeric else { return false }
        let offset = Int(first) * bytesPerSampleFrame
        for case let plane? in data {
            memmove(plane, plane + offset, byteCount - offset)
        }
        numberOfSamples = remaining
        timebase = Timebase(num: 1, den: newStart.timescale)
        timestamp = newStart.value
        duration = newDuration.value
        return true
    }

    convenience init?(array: [AudioFrame]) {
        guard let first = array.first, !first.data.isEmpty else { return nil }
        let perPlaneLimit = AudioFrame.maxDataSize / first.data.count
        var totalBytes = 0
        var totalDuration: Int64 = 0
        var totalPacketSize: Int32 = 0
        for frame in array {
            guard frame.audioFormat == first.audioFormat, frame.presentationOffset == first.presentationOffset,
                  frame.timebase.num == first.timebase.num, frame.timebase.den == first.timebase.den,
                  let bytes = frame.sampleByteCount, bytes <= perPlaneLimit - totalBytes
            else { return nil }
            let (duration, durationOverflow) = totalDuration.addingReportingOverflow(frame.duration)
            let (packetSize, sizeOverflow) = totalPacketSize.addingReportingOverflow(frame.size)
            guard !durationOverflow, !sizeOverflow else { return nil }
            totalDuration = duration
            totalPacketSize = packetSize
            totalBytes += bytes
        }

        self.init(dataSize: totalBytes, audioFormat: first.audioFormat)
        timebase = first.timebase
        timestamp = first.timestamp
        presentationOffset = first.presentationOffset
        position = first.position
        duration = totalDuration
        size = totalPacketSize
        let sampleSize = bytesPerSampleFrame
        numberOfSamples = UInt32(totalBytes / sampleSize)
        var offset = 0
        for frame in array {
            let bytes = Int(frame.numberOfSamples) * sampleSize
            for (i, source) in frame.data.enumerated() {
                guard let source else { return nil }
                data[i]?.advanced(by: offset).initialize(from: source, count: bytes)
            }
            offset += bytes
        }
    }

    deinit {
        for plane in data {
            plane?.deallocate()
        }
    }

    public func toFloat() -> [ContiguousArray<Float>] {
        let frameSize = bytesPerSampleFrame
        guard frameSize > 0 else { return [] }
        let byteCount = min(Int(numberOfSamples), dataSize / frameSize) * frameSize
        var array = [ContiguousArray<Float>]()
        for i in 0 ..< data.count {
            switch audioFormat.commonFormat {
            case .pcmFormatInt16:
                let capacity = byteCount / MemoryLayout<Int16>.size
                data[i]?.withMemoryRebound(to: Int16.self, capacity: capacity) { src in
                    var des = ContiguousArray<Float>(repeating: 0, count: Int(capacity))
                    for j in 0 ..< capacity {
                        des[j] = max(-1.0, min(Float(src[j]) / 32767.0, 1.0))
                    }
                    array.append(des)
                }
            case .pcmFormatInt32:
                let capacity = byteCount / MemoryLayout<Int32>.size
                data[i]?.withMemoryRebound(to: Int32.self, capacity: capacity) { src in
                    var des = ContiguousArray<Float>(repeating: 0, count: Int(capacity))
                    for j in 0 ..< capacity {
                        des[j] = max(-1.0, min(Float(src[j]) / 2_147_483_647.0, 1.0))
                    }
                    array.append(des)
                }
            default:
                let capacity = byteCount / MemoryLayout<Float>.size
                data[i]?.withMemoryRebound(to: Float.self, capacity: capacity) { src in
                    var des = ContiguousArray<Float>(repeating: 0, count: Int(capacity))
                    for j in 0 ..< capacity {
                        des[j] = src[j]
                    }
                    array.append(ContiguousArray<Float>(des))
                }
            }
        }
        return array
    }

    public func toPCMBuffer() -> AVAudioPCMBuffer? {
        guard let bytes = sampleByteCount,
              let pcmBuffer = AVAudioPCMBuffer(pcmFormat: audioFormat, frameCapacity: numberOfSamples)
        else {
            return nil
        }
        pcmBuffer.frameLength = pcmBuffer.frameCapacity
        for i in 0 ..< min(Int(pcmBuffer.format.channelCount), data.count) {
            switch audioFormat.commonFormat {
            case .pcmFormatInt16:
                let capacity = bytes / MemoryLayout<Int16>.size
                data[i]?.withMemoryRebound(to: Int16.self, capacity: capacity) { src in
                    pcmBuffer.int16ChannelData?[i].update(from: src, count: capacity)
                }
            case .pcmFormatInt32:
                let capacity = bytes / MemoryLayout<Int32>.size
                data[i]?.withMemoryRebound(to: Int32.self, capacity: capacity) { src in
                    pcmBuffer.int32ChannelData?[i].update(from: src, count: capacity)
                }
            default:
                let capacity = bytes / MemoryLayout<Float>.size
                data[i]?.withMemoryRebound(to: Float.self, capacity: capacity) { src in
                    pcmBuffer.floatChannelData?[i].update(from: src, count: capacity)
                }
            }
        }
        return pcmBuffer
    }

    /// Scale the PCM planes before handing them to CoreMedia.
    func applySoftwareGain(_ gain: Float) {
        guard gain.isFinite, gain > 1.0001, let byteCount = sampleByteCount else { return }
        for plane in data {
            guard let plane else { continue }
            switch commonFormat {
            case .pcmFormatInt16:
                let count = byteCount / MemoryLayout<Int16>.size
                plane.withMemoryRebound(to: Int16.self, capacity: count) { samples in
                    let peak = Double(Int16.max)
                    for index in 0..<count {
                        let sample = Float(Double(samples[index]) / peak)
                        samples[index] = Int16((Double(softClipBoostSample(sample * gain)) * peak).rounded())
                    }
                }
            case .pcmFormatInt32:
                let count = byteCount / MemoryLayout<Int32>.size
                plane.withMemoryRebound(to: Int32.self, capacity: count) { samples in
                    let peak = Double(Int32.max)
                    for index in 0..<count {
                        let sample = Float(Double(samples[index]) / peak)
                        samples[index] = Int32((Double(softClipBoostSample(sample * gain)) * peak).rounded())
                    }
                }
            case .pcmFormatFloat32:
                let count = byteCount / MemoryLayout<Float>.size
                plane.withMemoryRebound(to: Float.self, capacity: count) { samples in
                    for index in 0..<count {
                        samples[index] = softClipBoostSample(samples[index] * gain)
                    }
                }
            case .pcmFormatFloat64:
                let count = byteCount / MemoryLayout<Double>.size
                plane.withMemoryRebound(to: Double.self, capacity: count) { samples in
                    for index in 0..<count {
                        samples[index] = Double(softClipBoostSample(Float(samples[index]) * gain))
                    }
                }
            default:
                break
            }
        }
    }

    public func toCMSampleBuffer() -> CMSampleBuffer? {
        guard let dataByteSize = sampleByteCount else { return nil }
        var outBlockListBuffer: CMBlockBuffer?
        CMBlockBufferCreateEmpty(allocator: kCFAllocatorDefault, capacity: UInt32(data.count), flags: 0, blockBufferOut: &outBlockListBuffer)
        guard let outBlockListBuffer else {
            return nil
        }
        let sampleSize = bytesPerSampleFrame
        let sampleCount = CMItemCount(numberOfSamples)
        for plane in data {
            guard let plane else { return nil }
            var outBlockBuffer: CMBlockBuffer?
            CMBlockBufferCreateWithMemoryBlock(
                allocator: kCFAllocatorDefault,
                memoryBlock: nil,
                blockLength: dataByteSize,
                blockAllocator: kCFAllocatorDefault,
                customBlockSource: nil,
                offsetToData: 0,
                dataLength: dataByteSize,
                flags: kCMBlockBufferAssureMemoryNowFlag,
                blockBufferOut: &outBlockBuffer
            )
            if let outBlockBuffer {
                CMBlockBufferReplaceDataBytes(
                    with: plane,
                    blockBuffer: outBlockBuffer,
                    offsetIntoDestination: 0,
                    dataLength: dataByteSize
                )
                CMBlockBufferAppendBufferReference(
                    outBlockListBuffer,
                    targetBBuf: outBlockBuffer,
                    offsetToData: 0,
                    dataLength: CMBlockBufferGetDataLength(outBlockBuffer),
                    flags: 0
                )
            }
        }
        var sampleBuffer: CMSampleBuffer?
        // 因为sampleRate跟timescale没有对齐，所以导致杂音。所以要让duration为invalid
//        let duration = CMTime(value: CMTimeValue(sampleCount), timescale: CMTimeScale(audioFormat.sampleRate))
        let duration = CMTime.invalid
        let timing = CMSampleTimingInfo(duration: duration, presentationTimeStamp: presentationTime, decodeTimeStamp: .invalid)
        let sampleSizeEntryCount: CMItemCount
        let sampleSizeArray: [Int]?
        if audioFormat.isInterleaved {
            sampleSizeEntryCount = 1
            sampleSizeArray = [sampleSize]
        } else {
            sampleSizeEntryCount = 0
            sampleSizeArray = nil
        }
        CMSampleBufferCreateReady(allocator: kCFAllocatorDefault, dataBuffer: outBlockListBuffer, formatDescription: audioFormat.formatDescription, sampleCount: sampleCount, sampleTimingEntryCount: 1, sampleTimingArray: [timing], sampleSizeEntryCount: sampleSizeEntryCount, sampleSizeArray: sampleSizeArray, sampleBufferOut: &sampleBuffer)
        return sampleBuffer
    }
}

public final class VideoVTBFrame: PlaybackFrame {
    var presentationOffset = CMTime.zero
    public var timebase = Timebase.defaultValue
    // 交叉视频的duration会不准，直接减半了
    public var duration: Int64 = 0
    public var position: Int64 = 0
    public var timestamp: Int64 = 0
    public var size: Int32 = 0
    public let fps: Float
    public let isDovi: Bool
    public var edrMetaData: EDRMetaData? = nil
    var corePixelBuffer: PixelBufferProtocol?
    init(fps: Float, isDovi: Bool) {
        self.fps = fps
        self.isDovi = isDovi
    }
}

extension VideoVTBFrame {
    #if !os(tvOS)
    @available(iOS 16, *)
    var edrMetadata: CAEDRMetadata? {
        let transfer = corePixelBuffer?.transferFunction
        if transfer == kCVImageBufferTransferFunction_ITU_R_2100_HLG || edrMetaData?.ambientViewingEnvironment != nil && transfer == nil {
            if #available(macOS 14.0, iOS 17.0, *),
               let data = edrMetaData?.ambientInfo ?? attachedMetadata(kCVImageBufferAmbientViewingEnvironmentKey)
            {
                return CAEDRMetadata.hlg(ambientViewingEnvironment: data)
            }
            return CAEDRMetadata.hlg
        }

        let displayData = edrMetaData?.displayInfo ?? attachedMetadata(kCVImageBufferMasteringDisplayColorVolumeKey)
        let contentData = edrMetaData?.contentInfo ?? attachedMetadata(kCVImageBufferContentLightLevelInfoKey)
        if displayData != nil || contentData != nil {
            return CAEDRMetadata.hdr10(displayInfo: displayData, contentInfo: contentData, opticalOutputScale: 10_000)
        }
        if transfer == kCVImageBufferTransferFunction_SMPTE_ST_2084_PQ {
            return CAEDRMetadata.hdr10(minLuminance: 0.1, maxLuminance: 1000, opticalOutputScale: 10_000)
        }
        return nil
    }
    private func attachedMetadata(_ key: CFString) -> Data? {
        guard let buffer = corePixelBuffer?.cvPixelBuffer else { return nil }
        return CVBufferCopyAttachment(buffer, key, nil) as? Data
    }
    #endif
}

public struct EDRMetaData {
    var displayData: MasteringDisplayMetadata?
    var contentData: ContentLightMetadata?
    var ambientViewingEnvironment: AmbientViewingEnvironment?

    var displayInfo: Data? { displayData.map { withUnsafeBytes(of: $0) { Data($0) } } }
    var contentInfo: Data? { contentData.map { withUnsafeBytes(of: $0) { Data($0) } } }
    var ambientInfo: Data? { ambientViewingEnvironment.map { withUnsafeBytes(of: $0) { Data($0) } } }

    func attachMissingMetadata(to pixelBuffer: CVPixelBuffer) {
        func attach(_ data: Data?, key: CFString) {
            if let data, CVBufferCopyAttachment(pixelBuffer, key, nil) == nil {
                CVBufferSetAttachment(pixelBuffer, key, data as CFData, .shouldPropagate)
            }
        }
        attach(displayInfo, key: kCVImageBufferMasteringDisplayColorVolumeKey)
        attach(contentInfo, key: kCVImageBufferContentLightLevelInfoKey)
        if #available(macOS 12.0, iOS 15.0, tvOS 15.0, *) {
            attach(ambientInfo, key: kCVImageBufferAmbientViewingEnvironmentKey)
        }
    }
}

public struct MasteringDisplayMetadata {
    let display_primaries_g_x: UInt16
    let display_primaries_g_y: UInt16
    let display_primaries_b_x: UInt16
    let display_primaries_b_y: UInt16
    let display_primaries_r_x: UInt16
    let display_primaries_r_y: UInt16
    let white_point_x: UInt16
    let white_point_y: UInt16
    let maxLuminance: UInt32
    let minLuminance: UInt32
}

public struct ContentLightMetadata {
    let MaxCLL: UInt16
    let MaxFALL: UInt16
}

// https://developer.apple.com/documentation/technotes/tn3145-hdr-video-metadata
public struct AmbientViewingEnvironment {
    let ambient_illuminance: UInt32
    let ambient_light_x: UInt16
    let ambient_light_y: UInt16
}
