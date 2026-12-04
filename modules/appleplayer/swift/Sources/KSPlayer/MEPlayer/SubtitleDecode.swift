//
//  SubtitleDecode.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/11.
//

import CoreGraphics
import CoreMedia
import Foundation
import Libavformat
import Libavutil
#if canImport(UIKit)
import UIKit
#else
import AppKit
#endif
class SubtitleDecode: DecodeProtocol {
    /// Sanity ceiling for `AVCodecContext.subtitle_header`. A real ASS/SSA
    /// header block is a few hundred bytes; 4 MiB is far past anything a
    /// container legitimately carries, so a larger advertised size is treated
    /// as corrupt rather than trusted as an allocation length.
    static let maxSubtitleHeaderSize = 4 << 20

    private var codecContext: UnsafeMutablePointer<AVCodecContext>?
    private let scale = VideoSwresample(dstFormat: AV_PIX_FMT_ARGB, isDovi: false)
    private let containerStartTime: CMTime
    private let assParse = AssParse()
    required init(assetTrack: FFmpegAssetTrack, options: KSOptions) {
        containerStartTime = assetTrack.startTime
        do {
            codecContext = try assetTrack.createContext(options: options)
            // `subtitle_header` is a raw FFmpeg buffer of `subtitle_header_size`
            // bytes with no guarantee of a trailing NUL, so String(cString:)
            // could read past the allocation looking for one. Decode exactly
            // the advertised length instead, and refuse an implausible one.
            if let context = codecContext,
               let header = Self.decodeHeader(context.pointee.subtitle_header, size: Int(context.pointee.subtitle_header_size))
            {
                _ = assParse.canParse(scanner: Scanner(string: header))
            }
        } catch {
            KSLog(error as CustomStringConvertible)
        }
    }

    static func decodeHeader(_ pointer: UnsafePointer<UInt8>?, size: Int) -> String? {
        guard let pointer, size > 0, size <= maxSubtitleHeaderSize else { return nil }
        let buffer = UnsafeBufferPointer(start: pointer, count: size)
        let length = buffer.firstIndex(of: 0) ?? size
        guard length > 0 else { return nil }
        return String(decoding: buffer.prefix(length), as: UTF8.self)
    }

    func decode() {}

    func decodeFrame(from packet: Packet, completionHandler: @escaping (Result<MEFrame, Error>) -> Void) {
        guard let codecContext, let corePacket = packet.corePacket else {
            return
        }
        var subtitle = AVSubtitle()
        defer { Self.freeSubtitle(&subtitle) }
        var gotsubtitle = Int32(0)
        let result = avcodec_decode_subtitle2(codecContext, &subtitle, &gotsubtitle, corePacket)
        guard result >= 0 else {
            // A corrupt subtitle packet should not stop decoding the track.
            KSLog(NSError(errorCode: .codecSubtitleSendPacket, avErrorCode: result))
            return
        }
        if gotsubtitle == 0 {
            return
        }
        let timestamp = packet.timestamp
        let timebase = packet.assetTrack.timebase
        // `AV_NOPTS_VALUE` converts to an invalid CMTime whose `seconds` is
        // NaN; a NaN cue start poisons the subtitle timeline forever.
        let packetStart = packet.timebase.cmtime(for: timestamp)
        let presentationOffset = packet.presentationOffset
        let hasPresentationOffset = presentationOffset.isNumeric && presentationOffset != .zero
        let adjustedPacketStart: CMTime
        if packetStart.isNumeric, hasPresentationOffset {
            adjustedPacketStart = packetStart + presentationOffset
        } else {
            adjustedPacketStart = packetStart
        }
        let startOffset = adjustedPacketStart.isNumeric ? (adjustedPacketStart - containerStartTime).seconds : 0
        var start = startOffset + TimeInterval(subtitle.start_display_time) / 1000.0
        if !start.isFinite { start = 0 }
        var duration = 0.0
        // Keep the cue's span in whole ticks. Converting the duration through
        // `Double` truncated 1001 ms at 1/1000 to 1000 ticks, which made the
        // accurate-seek filter drop a cue that was still on screen.
        var durationTicks: Int64 = 0
        if subtitle.end_display_time != UInt32.max, subtitle.end_display_time >= subtitle.start_display_time {
            duration = TimeInterval(subtitle.end_display_time - subtitle.start_display_time) / 1000.0
            if duration > 0 {
                // `end_display_time` is the cue's end offset from the packet
                // start, so it is also the frame's duration.
                durationTicks = Self.ticks(fromMilliseconds: Int64(subtitle.end_display_time), timebase: timebase)
            }
        }
        if duration == 0, packet.duration > 0 {
            let packetDuration = timebase.cmtime(for: packet.duration)
            if packetDuration.isNumeric {
                duration = packetDuration.seconds
                durationTicks = addClamped(
                    packet.duration,
                    Self.ticks(fromMilliseconds: Int64(subtitle.start_display_time), timebase: timebase)
                )
            }
        }
        if !duration.isFinite || duration < 0 {
            duration = 0
            durationTicks = 0
        }
        var parts = text(subtitle: subtitle)
        /// 不用preSubtitleFrame来进行更新end。而是插入一个空的字幕来更新字幕。
        /// 因为字幕有可能不按顺序解码。这样就会导致end比start小，然后这个字幕就不会被清空了。
        if parts.isEmpty {
            parts.append(SubtitlePart(0, 0, attributedString: nil))
        }
        let frameTimestamp: Int64
        if timestamp != Int64.min, hasPresentationOffset, timebase.num > 0, timebase.den > 0, presentationOffset.timescale > 0 {
            let offsetTicks = av_rescale_q(
                presentationOffset.value,
                AVRational(num: 1, den: presentationOffset.timescale),
                timebase.rational
            )
            frameTimestamp = addClamped(timestamp, offsetTicks)
        } else {
            frameTimestamp = timestamp
        }
        for part in parts {
            part.start = start
            if duration == 0 {
                part.end = .infinity
            } else {
                part.end = start + duration
            }
            let frame = SubtitleFrame(part: part, timebase: timebase)
            frame.timestamp = frameTimestamp
            frame.duration = durationTicks
            completionHandler(.success(frame))
        }
    }

    /// Converts a millisecond cue offset to whole `timebase` ticks, keeping
    /// exact integers where `Timebase.getPosition(from:)` truncates them.
    /// Rounds up where the time base is coarser than a millisecond: 1,001 ms
    /// at `1/100` is 100.1 ticks, and rounding it down to 100 made the
    /// accurate-seek filter treat a cue still on screen at 1.0005 s as
    /// expired.
    private static func ticks(fromMilliseconds milliseconds: Int64, timebase: Timebase) -> Int64 {
        av_rescale_q_rnd(milliseconds, AVRational(num: 1, den: 1000), timebase.rational, AV_ROUND_UP)
    }

    func doFlushCodec() {
        if let codecContext {
            avcodec_flush_buffers(codecContext)
        }
    }

    deinit {
        // `FFmpegDecode.shutdown()` is not always reached (a subtitle track
        // dropped without an explicit teardown leaked its codec context and
        // the swscale scratch state); `shutdown()` is idempotent, so running
        // it again from here is safe.
        shutdown()
    }

    func shutdown() {
        scale.shutdown()
        // avcodec_free_context also closes the codec; calling avcodec_close
        // first then freeing left a second, already-freed context behind and
        // made a repeated shutdown() unsafe.
        if codecContext != nil {
            avcodec_free_context(&codecContext)
        }
        codecContext = nil
    }

    static func freeSubtitle(_ subtitle: inout AVSubtitle) {
        // avsubtitle_free dereferences every rectangle. Keep all owned
        // rectangles, including entries beyond the rendering limit.
        var count = 0
        if let rects = subtitle.rects {
            for i in 0 ..< Int(subtitle.num_rects) {
                guard let rect = rects[i] else { continue }
                rects[count] = rect
                count += 1
            }
        }
        subtitle.num_rects = UInt32(count)
        avsubtitle_free(&subtitle)
    }

    func text(subtitle: AVSubtitle) -> [SubtitlePart] {
        guard let rects = subtitle.rects, subtitle.num_rects > 0 else { return [] }
        var parts = [SubtitlePart]()
        var images = [(CGRect, CGImage)]()
        var origin: CGPoint = .zero
        var attributedString: NSMutableAttributedString?
        for i in 0 ..< min(Int(subtitle.num_rects), 256) {
            guard let rect = rects[i]?.pointee else {
                continue
            }
            if i == 0 {
                origin = CGPoint(x: Int(rect.x), y: Int(rect.y))
            }
            if let text = rect.text {
                if attributedString == nil {
                    attributedString = NSMutableAttributedString()
                }
                attributedString?.append(NSAttributedString(string: String(cString: text)))
            } else if let ass = rect.ass {
                let scanner = Scanner(string: String(cString: ass))
                if let group = assParse.parsePart(scanner: scanner) {
                    parts.append(group)
                }
            } else if rect.type == SUBTITLE_BITMAP {
                if let image = scale.transfer(format: AV_PIX_FMT_PAL8, width: rect.w, height: rect.h, data: Array(tuple: rect.data), linesize: Array(tuple: rect.linesize))?.cgImage() {
                    images.append((CGRect(x: Int(rect.x), y: Int(rect.y), width: Int(rect.w), height: Int(rect.h)), image))
                }
            }
        }
        let canvasSize: CGSize?
        if let context = codecContext?.pointee, context.width > 0, context.height > 0 {
            canvasSize = CGSize(width: Int(context.width), height: Int(context.height))
        } else {
            canvasSize = nil
        }
        if images.count > 0 {
            let part = SubtitlePart(0, 0, attributedString: nil)
            let combined = CGImage.combine(images: images)
            let bitmapRect: CGRect?
            if images.count == 1 {
                let rect = images[0].0
                origin = rect.origin
                bitmapRect = rect
            } else {
                origin = .zero
                if let combined {
                    bitmapRect = CGRect(x: 0, y: 0, width: combined.width, height: combined.height)
                } else {
                    bitmapRect = nil
                }
            }
            var image: UIImage?
            // 因为字幕需要有透明度,所以不能用jpg；tif在iOS支持没有那么好，会有绿色背景； 用heic格式，展示的时候会卡主线程；所以最终用png。
            if let data = combined?.data(type: .png, quality: 0.2) {
                image = UIImage(data: data)
            }
            part.image = image
            part.origin = origin
            part.imageRect = image != nil ? bitmapRect : nil
            part.canvasSize = image != nil ? canvasSize : nil
            parts.append(part)
        }
        if let attributedString {
            parts.append(SubtitlePart(0, 0, attributedString: attributedString))
        }
        return parts
    }
}
