//
//  FFmpegDecode.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//

import AVFoundation
import Foundation
import Libavcodec
import Libavutil

class FFmpegDecode: DecodeProtocol {
    private let options: KSOptions
    private let resourceLock = NSRecursiveLock()
    private var isDecoding = false
    private var isShutDown = false
    private var coreFrame: UnsafeMutablePointer<AVFrame>? = av_frame_alloc()
    private var codecContext: UnsafeMutablePointer<AVCodecContext>?
    private var nextTimestamp: (value: Int64, timebase: Timebase)?
    private var lastPacketPresentationOffset = CMTime.zero
    private var lastPacketTimelineEpoch: UInt64?
    private var lastClosedCaptionsOffset: CMTime?
    private var hardwareDecode: Bool
    private(set) var isHardwareDecoding = false
    private var didRebuildHardware = false
    let assetTrack: FFmpegAssetTrack
    private let frameChange: FrameChange
    private let filter: MEFilter
    init(assetTrack: FFmpegAssetTrack, options: KSOptions, forceSoftware: Bool = false) {
        self.options = options
        self.assetTrack = assetTrack
        let forceSoftwareContext = forceSoftware || assetTrack.forceSoftwareDecode
        hardwareDecode = assetTrack.mediaType == .video && options.hardwareDecode && !forceSoftwareContext
        filter = MEFilter(timebase: assetTrack.timebase, isAudio: assetTrack.mediaType == .audio, nominalFrameRate: assetTrack.sourceFrameRate ?? assetTrack.nominalFrameRate, options: options, additionalVideoFilters: assetTrack.additionalVideoFilters)
        if assetTrack.mediaType == .video {
            frameChange = VideoSwresample(fps: assetTrack.nominalFrameRate, isDovi: assetTrack.dovi != nil)
        } else {
            frameChange = AudioSwresample(audioDescriptor: assetTrack.audioDescriptor!)
        }
        if !openCodec(hardware: forceSoftwareContext ? false : nil), hardwareDecode {
            _ = openSoftwareCodec()
        }
    }

    deinit { shutdown() }

    private func openCodec(hardware: Bool?) -> Bool {
        do {
            codecContext = try assetTrack.createContext(options: options, hardwareDecode: hardware)
            codecContext?.pointee.time_base = assetTrack.timebase.rational
            return true
        } catch {
            KSLog(error as CustomStringConvertible)
            return false
        }
    }

    private func openSoftwareCodec() -> Bool {
        hardwareDecode = false
        isHardwareDecoding = false
        return openCodec(hardware: false)
    }

    private enum HardwareFailure {
        case external
        case softwareFormat
    }

    func decodeFrame(from packet: Packet, completionHandler: @escaping (Result<MEFrame, Error>) -> Void) {
        decodeFrame(from: packet, whileValid: { true }, completionHandler: completionHandler)
    }

    func decodeFrame(from packet: Packet, whileValid: () -> Bool, completionHandler: @escaping (Result<MEFrame, Error>) -> Void) {
        resourceLock.lock()
        defer { resourceLock.unlock() }
        guard !isShutDown, !isDecoding, whileValid() else { return }
        guard codecContext != nil else {
            completionHandler(.failure(NSError(errorCode: .codecContextCreate)))
            return
        }
        isDecoding = true
        defer {
            isDecoding = false
            if isShutDown { releaseResources() }
        }
        while let codecContext, whileValid(),
              let failure = decodePacket(packet, codecContext: codecContext, whileValid: whileValid, completionHandler: completionHandler)
        {
            guard !isShutDown, whileValid() else { return }
            avcodec_free_context(&self.codecContext)
            filter.flush()
            if failure == .external, !didRebuildHardware {
                didRebuildHardware = true
                if openCodec(hardware: true) {
                    continue
                }
            }
            if !openSoftwareCodec() {
                completionHandler(.failure(NSError(errorCode: .codecContextCreate)))
                return
            }
        }
    }

    func drain(whileValid: () -> Bool, completionHandler: (Result<MEFrame, Error>) -> Void) {
        resourceLock.lock()
        defer { resourceLock.unlock() }
        guard !isShutDown, !isDecoding, let codecContext, whileValid() else { return }
        isDecoding = true
        defer {
            isDecoding = false
            if isShutDown { releaseResources() }
        }
        _ = decodePacket(nil, codecContext: codecContext, whileValid: whileValid, completionHandler: completionHandler)
    }

    private func ensureClosedCaptionsTrack() -> FFmpegAssetTrack? {
        assetTrack.ensureClosedCaptionsTrack(options: options)
    }

    private func decodePacket(_ packet: Packet?, codecContext: UnsafeMutablePointer<AVCodecContext>, whileValid: () -> Bool = { true }, completionHandler: (Result<MEFrame, Error>) -> Void) -> HardwareFailure? {
        if let packet {
            lastPacketPresentationOffset = packet.presentationOffset
            lastPacketTimelineEpoch = packet.timelineEpoch
        }
        let sendRet = avcodec_send_packet(codecContext, packet?.corePacket)
        var sentPacket = sendRet == 0
        if !sentPacket, sendRet != AVError.tryAgain.code {
            return hardwareDecode && sendRet == AVError.external.code ? .external : nil
        }
        // 需要avcodec_send_packet之后，properties的值才会变成FF_CODEC_PROPERTY_CLOSED_CAPTIONS
        // Always discover in-band CEA-608 tracks even when automatic subtitle
        // selection is off so callers can list and manually select them.
        if packet != nil, whileValid(), assetTrack.mediaType == .video,
           Int32(codecContext.pointee.properties) & FF_CODEC_PROPERTY_CLOSED_CAPTIONS != 0
        {
            _ = ensureClosedCaptionsTrack()
        }
        while !isShutDown, whileValid() {
            let result = avcodec_receive_frame(codecContext, coreFrame)
            if result == 0, let inputFrame = coreFrame {
                isHardwareDecoding = inputFrame.pointee.format == AV_PIX_FMT_VIDEOTOOLBOX.rawValue
                if packet != nil, hardwareDecode, inputFrame.pointee.format != AV_PIX_FMT_VIDEOTOOLBOX.rawValue {
                    av_frame_unref(inputFrame)
                    return .softwareFormat
                }
                var displayData: MasteringDisplayMetadata?
                var contentData: ContentLightMetadata?
                var ambientViewingEnvironment: AmbientViewingEnvironment?
                var hasHDRVivid = false
                // filter之后，side_data信息会丢失，所以放在这里
                if inputFrame.pointee.nb_side_data > 0 {
                    for i in 0 ..< inputFrame.pointee.nb_side_data {
                        if let sideData = inputFrame.pointee.side_data[Int(i)]?.pointee {
                            if sideData.type == AV_FRAME_DATA_A53_CC {
                                guard whileValid() else { break }
                                let captionOffset = packet?.presentationOffset ?? lastPacketPresentationOffset
                                let captionEpoch = packet?.timelineEpoch ?? lastPacketTimelineEpoch
                                if let closedCaptionsTrack = ensureClosedCaptionsTrack(),
                                   let subtitle = closedCaptionsTrack.subtitle
                                {
                                    let switchedVideoVariant = assetTrack.noteClosedCaptionsSourceVideo()
                                    let startsDiscontinuity = switchedVideoVariant
                                        || (lastClosedCaptionsOffset.map { $0 != captionOffset } ?? false)
                                    if let captions = Self.closedCaptionsPacket(
                                        sideData: sideData,
                                        frame: inputFrame.pointee,
                                        source: packet,
                                        track: closedCaptionsTrack,
                                        sourceTimebase: packet?.timebase ?? assetTrack.timebase,
                                        presentationOffset: captionOffset,
                                        startsTimestampDiscontinuity: startsDiscontinuity,
                                        timelineEpoch: captionEpoch
                                    ), whileValid() {
                                        lastClosedCaptionsOffset = captionOffset
                                        subtitle.putPacket(packet: captions)
                                    }
                                }
                            } else if sideData.type == AV_FRAME_DATA_SEI_UNREGISTERED {
                                let size = sideData.size
                                if size > AV_UUID_LEN, let base = sideData.data {
                                    let payload = UnsafeBufferPointer(start: base + Int(AV_UUID_LEN), count: Int(size) - Int(AV_UUID_LEN))
                                    if let text = decodeSEIText(payload) {
                                        options.sei(string: text)
                                    }
                                }
                            } else if sideData.type == AV_FRAME_DATA_DYNAMIC_HDR_VIVID {
                                hasHDRVivid = true
                            } else if sideData.type == AV_FRAME_DATA_MASTERING_DISPLAY_METADATA,
                                      let rawData = sideData.data,
                                      sideData.size >= MemoryLayout<AVMasteringDisplayMetadata>.size
                            {
                                let data = rawData.withMemoryRebound(to: AVMasteringDisplayMetadata.self, capacity: 1) { $0 }.pointee
                                // Each half is optional; a stream may carry only
                                // luminance or only primaries. Values come from the
                                // bitstream, so clamp instead of trapping.
                                if data.has_primaries != 0 || data.has_luminance != 0 {
                                    let hasPrimaries = data.has_primaries != 0
                                    let hasLuminance = data.has_luminance != 0
                                    func chroma(_ value: AVRational) -> UInt16 {
                                        hasPrimaries ? UInt16(scaledMetadata(value, scale: 50_000, maximum: Double(UInt16.max))).bigEndian : 0
                                    }
                                    func luminance(_ value: AVRational) -> UInt32 {
                                        hasLuminance ? UInt32(scaledMetadata(value, scale: 10_000, maximum: Double(UInt32.max))).bigEndian : 0
                                    }
                                    displayData = MasteringDisplayMetadata(
                                        display_primaries_g_x: chroma(data.display_primaries.1.0),
                                        display_primaries_g_y: chroma(data.display_primaries.1.1),
                                        display_primaries_b_x: chroma(data.display_primaries.2.0),
                                        display_primaries_b_y: chroma(data.display_primaries.2.1),
                                        display_primaries_r_x: chroma(data.display_primaries.0.0),
                                        display_primaries_r_y: chroma(data.display_primaries.0.1),
                                        white_point_x: chroma(data.white_point.0),
                                        white_point_y: chroma(data.white_point.1),
                                        maxLuminance: luminance(data.max_luminance),
                                        minLuminance: luminance(data.min_luminance)
                                    )
                                }
                            } else if sideData.type == AV_FRAME_DATA_CONTENT_LIGHT_LEVEL,
                                      let rawData = sideData.data,
                                      sideData.size >= MemoryLayout<AVContentLightMetadata>.size
                            {
                                let data = rawData.withMemoryRebound(to: AVContentLightMetadata.self, capacity: 1) { $0 }.pointee
                                contentData = ContentLightMetadata(
                                    MaxCLL: UInt16(clamping: data.MaxCLL).bigEndian,
                                    MaxFALL: UInt16(clamping: data.MaxFALL).bigEndian
                                )
                            } else if sideData.type == AV_FRAME_DATA_AMBIENT_VIEWING_ENVIRONMENT,
                                      let rawData = sideData.data,
                                      sideData.size >= MemoryLayout<AVAmbientViewingEnvironment>.size
                            {
                                let data = rawData.withMemoryRebound(to: AVAmbientViewingEnvironment.self, capacity: 1) { $0 }.pointee
                                ambientViewingEnvironment = AmbientViewingEnvironment(
                                    ambient_illuminance: UInt32(scaledMetadata(data.ambient_illuminance, scale: 10_000, maximum: Double(UInt32.max))).bigEndian,
                                    ambient_light_x: UInt16(scaledMetadata(data.ambient_light_x, scale: 50_000, maximum: Double(UInt16.max))).bigEndian,
                                    ambient_light_y: UInt16(scaledMetadata(data.ambient_light_y, scale: 50_000, maximum: Double(UInt16.max))).bigEndian
                                )
                            }
                        }
                    }
                }
                if inputFrame.pointee.pts == Int64.min {
                    inputFrame.pointee.pts = inputFrame.pointee.best_effort_timestamp
                }
                filter.filter(inputFrame: inputFrame) { avframe, sinkTimebase in
                    guard !isShutDown else { return }
                    do {
                        var frame = try frameChange.change(avframe: avframe, hasHDRVivid: hasHDRVivid)
                        if let videoFrame = frame as? VideoVTBFrame, let pixelBuffer = videoFrame.corePixelBuffer {
                            if let pixelBuffer = pixelBuffer as? PixelBuffer {
                                pixelBuffer.formatDescription = assetTrack.formatDescription
                            }
                            if displayData != nil || contentData != nil || ambientViewingEnvironment != nil {
                                videoFrame.edrMetaData = EDRMetaData(displayData: displayData, contentData: contentData, ambientViewingEnvironment: ambientViewingEnvironment)
                            }
                        }
                        frame.timebase = sinkTimebase ?? filter.timebase
                        frame.size = packet?.size ?? 0
                        frame.position = packet?.position ?? -1
                        frame.duration = avframe.pointee.duration
                        if frame.duration == 0, avframe.pointee.sample_rate != 0, frame.timebase.num != 0 {
                            frame.duration = Int64(avframe.pointee.nb_samples) * Int64(frame.timebase.den) / (Int64(avframe.pointee.sample_rate) * Int64(frame.timebase.num))
                        }
                        var timestamp = sinkTimebase == nil ? avframe.pointee.best_effort_timestamp : avframe.pointee.pts
                        if sinkTimebase == nil, timestamp == Int64.min {
                            timestamp = avframe.pointee.pts
                            if timestamp == Int64.min {
                                timestamp = avframe.pointee.pkt_dts
                            }
                        }
                        if timestamp == Int64.min {
                            timestamp = nextTimestamp.map {
                                av_rescale_q($0.value, $0.timebase.rational, frame.timebase.rational)
                            } ?? 0
                        }
                        frame.timestamp = timestamp
                        nextTimestamp = (timestamp &+ frame.duration, frame.timebase)
                        completionHandler(.success(frame))
                    } catch {
                        completionHandler(.failure(error))
                    }
                }
                av_frame_unref(inputFrame)
            } else {
                if result == AVError.eof.code {
                    break
                } else if result == AVError.tryAgain.code {
                    if !sentPacket {
                        let retryRet = avcodec_send_packet(codecContext, packet?.corePacket)
                        sentPacket = true
                        if retryRet == 0 {
                            continue
                        }
                        if hardwareDecode, retryRet == AVError.external.code {
                            return .external
                        }
                    }
                    break
                } else if hardwareDecode, result == AVError.external.code {
                    return .external
                } else {
                    // Transient corrupt packets (common on live MPEG-TS / UDP / RTP
                    // streams) return AVERROR_INVALIDDATA or decoder warnings. Log
                    // and skip this packet instead of looping or killing the track.
                    let error = NSError(errorCode: assetTrack.mediaType == .audio ? .codecAudioReceiveFrame : .codecVideoReceiveFrame, avErrorCode: result)
                    KSLog(error)
                    break
                }
            }
        }
        return nil
    }

    static func closedCaptionsPacket(
        sideData: AVFrameSideData,
        frame: AVFrame,
        source: Packet?,
        track: FFmpegAssetTrack,
        sourceTimebase: Timebase? = nil,
        presentationOffset: CMTime? = nil,
        startsTimestampDiscontinuity: Bool? = nil,
        timelineEpoch: UInt64? = nil
    ) -> Packet? {
        guard let bytes = sideData.data, let size = Int32(exactly: sideData.size), size > 0 else { return nil }
        let original = source?.corePacket?.pointee
        let captions = Packet()
        // Frame side data is a slice. av_new_packet also supplies the zero
        // padding required when the caption decoder reads a compressed packet.
        guard let packet = captions.corePacket, av_new_packet(packet, size) == 0 else { return nil }
        packet.pointee.data.update(from: bytes, count: Int(size))
        let framePTS = frame.best_effort_timestamp == Int64.min ? frame.pts : frame.best_effort_timestamp
        var pts = framePTS == Int64.min ? original?.pts ?? Int64.min : framePTS
        var dts = original?.dts ?? frame.pkt_dts
        let srcTB = sourceTimebase ?? source?.timebase ?? track.timebase
        let dstTB = track.timebase
        if srcTB.num > 0, srcTB.den > 0, dstTB.num > 0, dstTB.den > 0,
           srcTB.num != dstTB.num || srcTB.den != dstTB.den
        {
            if pts != Int64.min {
                pts = av_rescale_q(pts, srcTB.rational, dstTB.rational)
            }
            if dts != Int64.min {
                dts = av_rescale_q(dts, srcTB.rational, dstTB.rational)
            }
        }
        packet.pointee.pts = pts
        packet.pointee.dts = dts
        packet.pointee.pos = original?.pos ?? -1
        packet.pointee.time_base = dstTB.rational
        packet.pointee.stream_index = track.trackID
        packet.pointee.flags |= AV_PKT_FLAG_KEY
        captions.assetTrack = track
        captions.presentationOffset = presentationOffset ?? source?.presentationOffset ?? .zero
        captions.startsTimestampDiscontinuity = startsTimestampDiscontinuity ?? source?.startsTimestampDiscontinuity ?? false
        captions.timelineEpoch = timelineEpoch ?? source?.timelineEpoch
        return captions
    }

    func doFlushCodec() {
        resourceLock.withLock {
            guard !isShutDown, !isDecoding else { return }
            nextTimestamp = nil
            lastPacketPresentationOffset = .zero
            lastPacketTimelineEpoch = nil
            lastClosedCaptionsOffset = nil
            filter.flush()
            if let codecContext {
                avcodec_flush_buffers(codecContext)
            }
        }
    }

    func shutdown() {
        resourceLock.withLock {
            guard !isShutDown else { return }
            isShutDown = true
            // A synchronous frame callback can shut down its own decoder.
            // Keep the current frame and filter alive until that call unwinds.
            if !isDecoding { releaseResources() }
        }
    }

    private func releaseResources() {
        filter.flush()
        av_frame_free(&coreFrame)
        avcodec_free_context(&codecContext)
        frameChange.shutdown()
    }

    func decode() {
        doFlushCodec()
    }
}

private func scaledMetadata(_ value: AVRational, scale: Double, maximum: Double) -> Double {
    let scaled = av_q2d(value) * scale
    guard !scaled.isNaN else { return 0 }
    return min(max(scaled.rounded(), 0), maximum)
}

// The SEI payload is borrowed from AVFrame and need not be NUL-terminated.
func decodeSEIText(_ payload: UnsafeBufferPointer<UInt8>) -> String? {
    let text = payload.prefix { $0 != 0 }
    return String(bytes: text, encoding: .utf8) ?? String(bytes: text, encoding: .isoLatin1)
}
