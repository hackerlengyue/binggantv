//
//  PixelBufferProtocol.swift
//  KSPlayer-iOS
//
//  Created by kintan on 2019/12/31.
//

import AVFoundation
import CoreVideo
import Foundation
import Libavutil
import simd
import VideoToolbox
#if canImport(UIKit)
import UIKit
#endif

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
        VTCreateCGImageFromCVPixelBuffer(self, options: nil, imageOut: &cgImage)
        return cgImage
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
        var buffers = [MTLBuffer?]()
        buffers.reserveCapacity(formats.count)
        var lineSize = [Int](repeating: 0, count: formats.count)
        let bytes = Array(tuple: frame.data)
        let strides = Array(tuple: frame.linesize)
        // No Metal device means no textures to fill; every plane stays nil and
        // `textures()` returns an empty array, which the renderer skips.
        let metalDevice = MetalRender.device
        for i in formats.indices {
            guard let metalDevice, i < widths.count, widths[i] > 0, heights[i] > 0 else {
                buffers.append(nil)
                continue
            }
            let alignment = metalDevice.minimumLinearTextureAlignment(for: formats[i])
            let bytesPerComponent = bitDepth > 8 ? 2 : 1
            let bytesPerPixel = planeCount == 1 ? 4 : (planeCount == 2 && i == 1 ? 2 : 1) * bytesPerComponent
            let activeTextureBytes = widths[i] * bytesPerPixel
            let dstBytesPerRow = activeTextureBytes.alignment(value: alignment)
            lineSize[i] = dstBytesPerRow
            let rowBytes = Int(av_image_get_linesize(format, frame.width, Int32(i)))
            let srcStride = Int(strides[i])
            let copyLength = min(rowBytes, abs(srcStride), dstBytesPerRow)
            guard copyLength > 0, let source = bytes[i],
                  heights[i] <= metalDevice.maxBufferLength / dstBytesPerRow,
                  let buffer = metalDevice.makeBuffer(length: heights[i] * dstBytesPerRow)
            else {
                buffers.append(nil)
                continue
            }
            let contents = buffer.contents()
            if copyLength == dstBytesPerRow, srcStride == dstBytesPerRow {
                contents.copyMemory(from: source, byteCount: heights[i] * dstBytesPerRow)
                buffers.append(buffer)
                continue
            }
            for row in 0 ..< heights[i] {
                let dstRow = contents.advanced(by: row * dstBytesPerRow)
                dstRow.copyMemory(from: source.advanced(by: row * srcStride), byteCount: copyLength)
                if copyLength < activeTextureBytes {
                    dstRow.advanced(by: copyLength).initializeMemory(as: UInt8.self, repeating: 0, count: activeTextureBytes - copyLength)
                }
            }
            buffers.append(buffer)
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
            image = scale.transfer(format: format, width: Int32(width), height: Int32(height), data: buffers.map { $0?.contents().assumingMemoryBound(to: UInt8.self) }, linesize: lineSize.map { Int32($0) }, fullRange: isFullRangeVideo)?.cgImage()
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
