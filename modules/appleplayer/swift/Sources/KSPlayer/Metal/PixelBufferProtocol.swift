//
//  PixelBufferProtocol.swift
//  KSPlayer-iOS
//
//  Created by kintan on 2019/12/31.
//

import AVFoundation
import CoreImage
import CoreVideo
import Foundation
import Libavutil
import simd
import VideoToolbox
#if canImport(UIKit)
import UIKit
#endif

private let pixelBufferImageContext = CIContext()
private let pixelBufferImageColorSpace = CGColorSpace(name: CGColorSpace.sRGB)

public protocol PixelBufferProtocol: AnyObject {
    var width: Int { get }
    var height: Int { get }
    var bitDepth: Int32 { get }
    var leftShift: UInt8 { get }
    var planeCount: Int { get }
    var formatDescription: CMVideoFormatDescription? { get }
    var aspectRatio: CGSize { get set }
    var yCbCrMatrix: CFString? { get set }
    var colorPrimaries: CFString? { get set }
    var transferFunction: CFString? { get set }
    var colorspace: CGColorSpace? { get set }
    var cvPixelBuffer: CVPixelBuffer? { get }
    var isFullRangeVideo: Bool { get }
    func cgImage() -> CGImage?
    func textures() -> [MTLTexture]
    func widthOfPlane(at planeIndex: Int) -> Int
    func heightOfPlane(at planeIndex: Int) -> Int
    func matche(formatDescription: CMVideoFormatDescription) -> Bool
}

extension PixelBufferProtocol {
    func cgImageOffMainActor() async -> CGImage? {
        guard !Task.isCancelled else { return nil }
        let conversion = Task.detached(priority: .userInitiated) { [self] in
            Task.isCancelled ? nil : cgImage()
        }
        return await withTaskCancellationHandler {
            let image = await conversion.value
            return Task.isCancelled ? nil : image
        } onCancel: {
            conversion.cancel()
        }
    }
}

extension PixelBufferProtocol {
    var size: CGSize { CGSize(width: width, height: height) }

    var resolvedYCbCrMatrix: CFString? {
        if let yCbCrMatrix { return yCbCrMatrix }
        if colorPrimaries == kCVImageBufferColorPrimaries_ITU_R_2020 {
            return kCVImageBufferYCbCrMatrix_ITU_R_2020
        }
        if colorPrimaries == kCVImageBufferColorPrimaries_ITU_R_709_2 {
            return kCVImageBufferYCbCrMatrix_ITU_R_709_2
        }
        return height >= 720 ? kCVImageBufferYCbCrMatrix_ITU_R_709_2 : nil
    }

    var resolvedColorSpace: CGColorSpace? {
        let transfer = transferFunction
        if transfer == kCVImageBufferTransferFunction_SMPTE_ST_2084_PQ ||
            transfer == kCVImageBufferTransferFunction_ITU_R_2100_HLG
        {
            return KSOptions.colorSpace(ycbcrMatrix: resolvedYCbCrMatrix, transferFunction: transfer, colorPrimaries: colorPrimaries)
        }
        return colorspace ?? KSOptions.colorSpace(ycbcrMatrix: resolvedYCbCrMatrix, transferFunction: transfer, colorPrimaries: colorPrimaries)
    }
}

extension CVPixelBuffer: PixelBufferProtocol {
    public var leftShift: UInt8 { 0 }
    public var cvPixelBuffer: CVPixelBuffer? { self }
    public var width: Int { CVPixelBufferGetWidth(self) }
    public var height: Int { CVPixelBufferGetHeight(self) }
    public var aspectRatio: CGSize {
        get {
            if let ratio = CVBufferCopyAttachment(self, kCVImageBufferPixelAspectRatioKey, nil) as? NSDictionary,
               let horizontal = (ratio[kCVImageBufferPixelAspectRatioHorizontalSpacingKey] as? NSNumber)?.intValue,
               let vertical = (ratio[kCVImageBufferPixelAspectRatioVerticalSpacingKey] as? NSNumber)?.intValue,
               horizontal > 0, vertical > 0
            {
                return CGSize(width: horizontal, height: vertical)
            } else {
                return CGSize(width: 1, height: 1)
            }
        }
        set {
            if let aspectRatio = newValue.aspectRatio {
                CVBufferSetAttachment(self, kCVImageBufferPixelAspectRatioKey, aspectRatio, .shouldPropagate)
            }
        }
    }

    var isPlanar: Bool { CVPixelBufferIsPlanar(self) }

    public var planeCount: Int { isPlanar ? CVPixelBufferGetPlaneCount(self) : 1 }
    public var formatDescription: CMVideoFormatDescription? {
        var formatDescription: CMVideoFormatDescription?
        let err = CMVideoFormatDescriptionCreateForImageBuffer(allocator: nil, imageBuffer: self, formatDescriptionOut: &formatDescription)
        if err != noErr {
            KSLog("Error at CMVideoFormatDescriptionCreateForImageBuffer \(err)")
        }
        return formatDescription
    }

    public var isFullRangeVideo: Bool {
        if let fullRange = CVBufferCopyAttachment(self, kCMFormatDescriptionExtension_FullRangeVideo, nil) as? Bool {
            return fullRange
        }
        switch CVPixelBufferGetPixelFormatType(self) {
        case kCVPixelFormatType_420YpCbCr8PlanarFullRange,
             kCVPixelFormatType_420YpCbCr8BiPlanarFullRange, kCVPixelFormatType_422YpCbCr8BiPlanarFullRange, kCVPixelFormatType_444YpCbCr8BiPlanarFullRange,
             kCVPixelFormatType_420YpCbCr10BiPlanarFullRange, kCVPixelFormatType_422YpCbCr10BiPlanarFullRange, kCVPixelFormatType_444YpCbCr10BiPlanarFullRange:
            return true
        default:
            return false
        }
    }

    public var attachmentsDic: CFDictionary? {
        CVBufferCopyAttachments(self, .shouldPropagate)
    }

    public var yCbCrMatrix: CFString? {
        get {
            CVBufferCopyAttachment(self, kCVImageBufferYCbCrMatrixKey, nil) as? NSString
        }
        set {
            if let newValue {
                CVBufferSetAttachment(self, kCVImageBufferYCbCrMatrixKey, newValue, .shouldPropagate)
            }
        }
    }

    public var colorPrimaries: CFString? {
        get {
            CVBufferCopyAttachment(self, kCVImageBufferColorPrimariesKey, nil) as? NSString
        }
        set {
            if let newValue {
                CVBufferSetAttachment(self, kCVImageBufferColorPrimariesKey, newValue, .shouldPropagate)
            }
        }
    }

    public var transferFunction: CFString? {
        get {
            CVBufferCopyAttachment(self, kCVImageBufferTransferFunctionKey, nil) as? NSString
        }
        set {
            if let newValue {
                CVBufferSetAttachment(self, kCVImageBufferTransferFunctionKey, newValue, .shouldPropagate)
            }
        }
    }

    public var colorspace: CGColorSpace? {
        get {
            #if os(macOS)
            return CVImageBufferGetColorSpace(self)?.takeUnretainedValue() ?? attachmentsDic.flatMap { CVImageBufferCreateColorSpaceFromAttachments($0)?.takeRetainedValue() }
            #else
            return attachmentsDic.flatMap { CVImageBufferCreateColorSpaceFromAttachments($0)?.takeRetainedValue() }
            #endif
        }
        set {
            if let newValue {
                CVBufferSetAttachment(self, kCVImageBufferCGColorSpaceKey, newValue, .shouldPropagate)
            }
        }
    }

    public var bitDepth: Int32 {
        CVPixelBufferGetPixelFormatType(self).bitDepth
    }

    public func cgImage() -> CGImage? {
        var cgImage: CGImage?
        let status = VTCreateCGImageFromCVPixelBuffer(self, options: nil, imageOut: &cgImage)
        if status == noErr, let cgImage {
            return cgImage
        }
        let image = CIImage(cvPixelBuffer: self)
        return pixelBufferImageContext.createCGImage(
            image, from: image.extent, format: .RGBA8, colorSpace: pixelBufferImageColorSpace
        )
    }

    public func widthOfPlane(at planeIndex: Int) -> Int {
        isPlanar ? CVPixelBufferGetWidthOfPlane(self, planeIndex) : width
    }

    public func heightOfPlane(at planeIndex: Int) -> Int {
        isPlanar ? CVPixelBufferGetHeightOfPlane(self, planeIndex) : height
    }

    func baseAddressOfPlane(at planeIndex: Int) -> UnsafeMutableRawPointer? {
        isPlanar ? CVPixelBufferGetBaseAddressOfPlane(self, planeIndex) : CVPixelBufferGetBaseAddress(self)
    }

    func bytesPerRowOfPlane(at planeIndex: Int) -> Int {
        isPlanar ? CVPixelBufferGetBytesPerRowOfPlane(self, planeIndex) : CVPixelBufferGetBytesPerRow(self)
    }

    public func textures() -> [MTLTexture] {
        MetalRender.texture(pixelBuffer: self)
    }

    public func matche(formatDescription: CMVideoFormatDescription) -> Bool {
        CMVideoFormatDescriptionMatchesImageBuffer(formatDescription, imageBuffer: self)
    }
}

class PixelBuffer: PixelBufferProtocol {
    let bitDepth: Int32
    let width: Int
    let height: Int
    let planeCount: Int
    var aspectRatio: CGSize
    let leftShift: UInt8
    let isFullRangeVideo: Bool
    var cvPixelBuffer: CVPixelBuffer? { nil }
    var colorPrimaries: CFString?
    var transferFunction: CFString?
    var yCbCrMatrix: CFString?
    var colorspace: CGColorSpace?
    var formatDescription: CMVideoFormatDescription? = nil
    private let format: AVPixelFormat
    private let formats: [MTLPixelFormat]
    private let widths: [Int]
    private let heights: [Int]
    private let buffers: [MTLBuffer?]
    private let lineSize: [Int]

    init(frame: AVFrame) {
        yCbCrMatrix = frame.colorspace.ycbcrMatrix
        colorPrimaries = frame.color_primaries.colorPrimaries
        transferFunction = frame.color_trc.transferFunction
        width = Int(frame.width)
        height = Int(frame.height)
        aspectRatio = frame.sample_aspect_ratio.size
        format = AVPixelFormat(rawValue: frame.format)
        isFullRangeVideo = format.isFullRange(frame.color_range)
        leftShift = format.leftShift
        bitDepth = format.bitDepth
        planeCount = Int(format.planeCount)
        let sourceFormat = format
        let dimensions = (0 ..< planeCount).map {
            sourceFormat.planeDimensions(width: Int(frame.width), height: Int(frame.height), plane: $0)
        }
        widths = dimensions.map(\.width)
        heights = dimensions.map(\.height)
        formats = KSOptions.pixelFormat(planeCount: planeCount, bitDepth: bitDepth)
        var buffers = [MTLBuffer?](repeating: nil, count: formats.count)
        var lineSize = [Int](repeating: 0, count: formats.count)
        let bytes = Array(tuple: frame.data)
        let strides = Array(tuple: frame.linesize)
        let sourceBuffers = Array(tuple: frame.buf).compactMap { $0?.pointee }
        // No Metal device means no textures to fill; every plane stays nil and
        // `textures()` returns an empty array, which the renderer skips.
        let metalDevice = MetalRender.device
        for i in formats.indices {
            guard let metalDevice, width > 0, height > 0, i < widths.count, i < bytes.count, i < strides.count,
                  metalDevice.supportsLinearTextureSize(width: widths[i], height: heights[i]),
                  let activeTextureBytes = formats[i].linearTextureRowBytes(width: widths[i]) else { continue }
            let alignment = metalDevice.minimumLinearTextureAlignment(for: formats[i])
            guard let dstBytesPerRow = activeTextureBytes.alignment(value: alignment), dstBytesPerRow > 0 else { continue }
            let (bufferLength, bufferOverflow) = heights[i].multipliedReportingOverflow(by: dstBytesPerRow)
            guard !bufferOverflow, bufferLength <= metalDevice.maxBufferLength else { continue }
            let rowBytes = Int(av_image_get_linesize(format, frame.width, Int32(i)))
            let srcStride = Int(strides[i])
            let copyLength = min(rowBytes, abs(srcStride), activeTextureBytes)
            let (lastSourceRowOffset, sourceOverflow) = (heights[i] - 1).multipliedReportingOverflow(by: srcStride)
            guard copyLength > 0, !sourceOverflow, let source = bytes[i] else { continue }
            // Refcounted video planes may share a backing buffer. Check both
            // ends of the rows, including frames with a negative stride.
            if !sourceBuffers.isEmpty {
                let bytesBeforeStart = lastSourceRowOffset < 0 ? lastSourceRowOffset.magnitude : 0
                let bytesAfterStart = UInt(max(0, lastSourceRowOffset))
                guard sourceBuffers.contains(where: { backing in
                    guard let base = backing.data, backing.size >= copyLength else { return false }
                    let (sourceOffset, offsetOverflow) = UInt(bitPattern: source).subtractingReportingOverflow(UInt(bitPattern: base))
                    let (sourceEnd, endOverflow) = sourceOffset.addingReportingOverflow(bytesAfterStart)
                    return !offsetOverflow && !endOverflow && sourceOffset >= bytesBeforeStart && sourceEnd <= UInt(backing.size - copyLength)
                }) else { continue }
            }
            guard let buffer = metalDevice.makeBuffer(length: bufferLength) else { continue }
            let contents = buffer.contents()
            if copyLength == dstBytesPerRow, srcStride == dstBytesPerRow {
                contents.copyMemory(from: source, byteCount: bufferLength)
            } else {
                for row in 0 ..< heights[i] {
                    let dstRow = contents.advanced(by: row * dstBytesPerRow)
                    dstRow.copyMemory(from: source.advanced(by: row * srcStride), byteCount: copyLength)
                    if copyLength < activeTextureBytes {
                        dstRow.advanced(by: copyLength).initializeMemory(as: UInt8.self, repeating: 0, count: activeTextureBytes - copyLength)
                    }
                }
            }
            buffers[i] = buffer
            lineSize[i] = dstBytesPerRow
        }
        self.lineSize = lineSize
        self.buffers = buffers
        colorspace = KSOptions.colorSpace(ycbcrMatrix: resolvedYCbCrMatrix, transferFunction: transferFunction, colorPrimaries: colorPrimaries)
    }

    func textures() -> [MTLTexture] {
        MetalRender.textures(formats: formats, widths: widths, heights: heights, buffers: buffers, lineSizes: lineSize)
    }

    func widthOfPlane(at planeIndex: Int) -> Int {
        widths[planeIndex]
    }

    func heightOfPlane(at planeIndex: Int) -> Int {
        heights[planeIndex]
    }

    func cgImage() -> CGImage? {
        let image: CGImage?
        if format == AV_PIX_FMT_RGB24 {
            guard let buffer = buffers.first ?? nil else { return nil }
            image = CGImage.make(rgbData: buffer.contents().assumingMemoryBound(to: UInt8.self), linesize: Int(lineSize[0]), width: width, height: height)
        } else {
            let scale = VideoSwresample(isDovi: false)
            image = scale.transfer(format: format, width: Int32(width), height: Int32(height), data: buffers.map { $0?.contents().assumingMemoryBound(to: UInt8.self) }, linesize: lineSize.map { Int32(clamping: $0) }, fullRange: isFullRangeVideo)?.cgImage()
            scale.shutdown()
        }
        return image
    }

    public func matche(formatDescription: CMVideoFormatDescription) -> Bool {
        self.formatDescription == formatDescription
    }
}

extension CGSize {
    var aspectRatio: NSDictionary? {
        if width != 0, height != 0, width != height {
            return [kCVImageBufferPixelAspectRatioHorizontalSpacingKey: width,
                    kCVImageBufferPixelAspectRatioVerticalSpacingKey: height]
        } else {
            return nil
        }
    }
}
