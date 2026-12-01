//
//  ThumbnailController.swift
//
//
//  Created by kintan on 12/27/23.
//

import AVFoundation
import Foundation
import Libavcodec
import Libavformat
#if canImport(UIKit)
import UIKit
#endif
public struct FFThumbnail {
    public let image: UIImage
    public let time: TimeInterval
}

public protocol ThumbnailControllerDelegate: AnyObject {
    func didUpdate(thumbnails: [FFThumbnail], forFile file: URL, withProgress: Int)
}

public class ThumbnailController {
    public weak var delegate: ThumbnailControllerDelegate?
    private let thumbnailCount: Int
    /// Options for `avformat_open_input`. Defaults to a bare `KSOptions()`, whose
    /// `inputFormatOptions(for:)` still pins `protocol_whitelist`, so no caller
    /// can open a URL through `concat:`/`pipe:`/`subfile:` by omitting this.
    private let options: KSOptions
    public init(thumbnailCount: Int = 100, options: KSOptions = KSOptions()) {
        self.thumbnailCount = thumbnailCount
        self.options = options
    }

    public func generateThumbnail(for url: URL, thumbWidth: Int32 = 240) async throws -> [FFThumbnail] {
        try await Task {
            try getPeeks(for: url, thumbWidth: thumbWidth)
        }.value
    }

    private func getPeeks(for url: URL, thumbWidth: Int32 = 240) throws -> [FFThumbnail] {
        guard thumbWidth > 0, thumbnailCount > 0 else { return [] }
        let urlString: String
        if url.isFileURL {
            urlString = url.path
        } else {
            urlString = url.absoluteString
        }
        var thumbnails = [FFThumbnail]()
        var formatCtx = avformat_alloc_context()
        defer {
            avformat_close_input(&formatCtx)
        }
        // The demuxer must not pick a protocol of its own: `nil` here left the
        // whitelist to FFmpeg's defaults, which admit the nested/file-reading
        // protocols (`concat:`, `subfile:`, `pipe:`) a remote playlist could
        // name. `inputFormatOptions(for:)` is the same choke point MEPlayerItem
        // uses, so a thumbnail can never open more than playback could.
        var avOptions = options.inputFormatOptions(for: url).avOptions
        defer {
            av_dict_free(&avOptions)
        }
        var result = avformat_open_input(&formatCtx, urlString, nil, &avOptions)
        guard result == 0, let formatCtx else {
            throw NSError(errorCode: .formatOpenInput, avErrorCode: result)
        }
        result = avformat_find_stream_info(formatCtx, nil)
        guard result == 0 else {
            throw NSError(errorCode: .formatFindStreamInfo, avErrorCode: result)
        }
        var videoStreamIndex = -1
        for i in 0 ..< Int32(formatCtx.pointee.nb_streams) {
            if formatCtx.pointee.streams[Int(i)]?.pointee.codecpar.pointee.codec_type == AVMEDIA_TYPE_VIDEO {
                videoStreamIndex = Int(i)
                break
            }
        }
        guard videoStreamIndex >= 0, let videoStream = formatCtx.pointee.streams[videoStreamIndex] else {
            throw NSError(description: "No video stream")
        }

        let videoAvgFrameRate = videoStream.pointee.avg_frame_rate
        if videoAvgFrameRate.den == 0 || av_q2d(videoAvgFrameRate) == 0 {
            throw NSError(description: "Avg frame rate = 0, ignore")
        }
        let codecContext = try videoStream.pointee.codecpar.pointee.createContext(options: nil)
        defer {
            var codecContext: UnsafeMutablePointer<AVCodecContext>? = codecContext
            avcodec_free_context(&codecContext)
        }
        let sourceWidth = codecContext.pointee.width
        let sourceHeight = codecContext.pointee.height
        guard let thumbHeight = Self.scaledHeight(width: thumbWidth, sourceWidth: sourceWidth, sourceHeight: sourceHeight) else { return thumbnails }
        let reScale = VideoSwresample(dstWidth: thumbWidth, dstHeight: thumbHeight, isDovi: false)
        defer { reScale.shutdown() }
//        let duration = formatCtx.pointee.duration
        // 因为是针对视频流来进行seek。所以不能直接取formatCtx的duration
        let streamTimeBase = videoStream.pointee.time_base
        guard formatCtx.pointee.duration > 0, streamTimeBase.num > 0, streamTimeBase.den > 0 else { return thumbnails }
        let duration = av_rescale_q(formatCtx.pointee.duration, AVRational(num: 1, den: AV_TIME_BASE), streamTimeBase)
        guard duration > 0 else { return thumbnails }
        let interval = max(1, duration / Int64(thumbnailCount))
        // Heap-allocate the packet: `av_read_frame` and `av_packet_unref` are
        // only ABI-compatible with a packet obtained from av_packet_alloc().
        // A stack `AVPacket()` left `buf`/side-data ownership undefined.
        guard let allocatedPacket = av_packet_alloc() else {
            throw NSError(description: "can not av_packet_alloc")
        }
        var packet: UnsafeMutablePointer<AVPacket>? = allocatedPacket
        defer { av_packet_free(&packet) }
        let packetHandle = allocatedPacket
        let timeBase = Timebase(streamTimeBase)
        var frame = av_frame_alloc()
        defer {
            av_frame_free(&frame)
        }
        guard let frame else {
            throw NSError(description: "can not av_frame_alloc")
        }
        // An absent start_time (Int64.min) used to poison every seek target.
        let streamStart = videoStream.pointee.start_time == Int64.min ? 0 : videoStream.pointee.start_time
        for i in 0 ..< thumbnailCount {
            let seek_pos = addClamped(streamStart, multiplyClamped(interval, Int64(i)))
            avcodec_flush_buffers(codecContext)
            result = av_seek_frame(formatCtx, Int32(videoStreamIndex), seek_pos, AVSEEK_FLAG_BACKWARD)
            guard result == 0 else {
                return thumbnails
            }
            avcodec_flush_buffers(codecContext)
            while av_read_frame(formatCtx, packetHandle) >= 0 {
                defer { av_packet_unref(packetHandle) }
                if packetHandle.pointee.stream_index == Int32(videoStreamIndex) {
                    if avcodec_send_packet(codecContext, packetHandle) < 0 {
                        break
                    }
                    let ret = avcodec_receive_frame(codecContext, frame)
                    if ret < 0 {
                        if ret == -EAGAIN {
                            continue
                        } else {
                            break
                        }
                    }
                    let image = reScale.transfer(frame: frame.pointee)?.cgImage().map {
                        UIImage(cgImage: $0)
                    }
                    let currentTimeStamp = frame.pointee.best_effort_timestamp
                    if let image {
                        let thumbnail = FFThumbnail(image: image, time: timeBase.cmtime(for: currentTimeStamp).seconds)
                        thumbnails.append(thumbnail)
                        delegate?.didUpdate(thumbnails: thumbnails, forFile: url, withProgress: i)
                    }
                    break
                }
            }
        }
        return thumbnails
    }

    static func scaledHeight(width: Int32, sourceWidth: Int32, sourceHeight: Int32) -> Int32? {
        guard width > 0, sourceWidth > 0, sourceHeight > 0 else { return nil }
        let height = Int64(width) * Int64(sourceHeight) / Int64(sourceWidth)
        return Int32(exactly: max(1, height))
    }
}
