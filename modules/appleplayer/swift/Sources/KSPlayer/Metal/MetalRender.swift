//
//  MetalRender.swift
//  KSPlayer-iOS
//
//  Created by kintan on 2020/1/11.
//
import Accelerate
import CoreVideo
import Foundation
import Metal
import os
import QuartzCore
import simd

class MetalRender {
    private let invalidation: OSAllocatedUnfairLock<Bool>

    init(invalidation: OSAllocatedUnfairLock<Bool>) {
        self.invalidation = invalidation
    }

    /// nil on headless machines and anywhere Metal has no device (CI, some VMs,
    /// a terminal-only test run). Callers must degrade, never force-unwrap.
    static let device: MTLDevice? = MTLCreateSystemDefaultDevice()
    /// nil when `device` is nil, or when no library/compiler is available.
    static let library: MTLLibrary? = {
        guard let device else { return nil }
        if let lib = device.makeDefaultLibrary() {
            return lib
        }
        return try? device.makeLibrary(source: embeddedShadersMetalSource, options: nil)
    }()

    private static let embeddedShadersMetalSource = """
    #include <metal_stdlib>
    using namespace metal;

    struct VertexIn
    {
        float4 pos [[attribute(0)]];
        float2 uv [[attribute(1)]];
    };

    struct VertexOut {
        float4 renderedCoordinate [[position]];
        float2 textureCoordinate;
    };

    vertex VertexOut mapTexture(VertexIn input [[stage_in]]) {
        VertexOut outVertex;
        outVertex.renderedCoordinate = input.pos;
        outVertex.textureCoordinate = input.uv;
        return outVertex;
    }

    vertex VertexOut mapSphereTexture(VertexIn input [[stage_in]], constant float4x4& uniforms [[ buffer(2) ]]) {
        VertexOut outVertex;
        outVertex.renderedCoordinate = uniforms * input.pos;
        outVertex.textureCoordinate = input.uv;
        return outVertex;
    }

    fragment half4 displayTexture(VertexOut mappingVertex [[ stage_in ]],
                                  texture2d<half, access::sample> texture [[ texture(0) ]]) {
        constexpr sampler s(address::clamp_to_edge, filter::linear);

        return half4(texture.sample(s, mappingVertex.textureCoordinate));
    }

    fragment half4 displayYUVTexture(VertexOut in [[ stage_in ]],
                                      texture2d<half> yTexture [[ texture(0) ]],
                                      texture2d<half> uTexture [[ texture(1) ]],
                                      texture2d<half> vTexture [[ texture(2) ]],
                                      sampler textureSampler [[ sampler(0) ]],
                                      constant float3x3& yuvToBGRMatrix [[ buffer(0) ]],
                                      constant float3& colorOffset [[ buffer(1) ]],
                                      constant uchar3& leftShift [[ buffer(2) ]])
    {
        half3 yuv;
        yuv.x = yTexture.sample(textureSampler, in.textureCoordinate).r;
        yuv.y = uTexture.sample(textureSampler, in.textureCoordinate).r;
        yuv.z = vTexture.sample(textureSampler, in.textureCoordinate).r;
        return half4(half3x3(yuvToBGRMatrix)*(yuv*half3(leftShift)+half3(colorOffset)), 1);
    }

    fragment half4 displayNV12Texture(VertexOut in [[ stage_in ]],
                                      texture2d<half> lumaTexture [[ texture(0) ]],
                                      texture2d<half> chromaTexture [[ texture(1) ]],
                                      sampler textureSampler [[ sampler(0) ]],
                                      constant float3x3& yuvToBGRMatrix [[ buffer(0) ]],
                                      constant float3& colorOffset [[ buffer(1) ]],
                                      constant uchar3& leftShift [[ buffer(2) ]])
    {
        half3 yuv;
        yuv.x = lumaTexture.sample(textureSampler, in.textureCoordinate).r;
        yuv.yz = chromaTexture.sample(textureSampler, in.textureCoordinate).rg;
        return half4(half3x3(yuvToBGRMatrix)*(yuv*half3(leftShift)+half3(colorOffset)), 1);
    }

    half3 shaderLinearize(half3 rgb) {
        rgb = pow(max(rgb,0), half3(4096.0/(2523 * 128)));
        rgb = max(rgb - half3(3424./4096), 0.0) / (half3(2413./4096 * 32) - half3(2392./4096 * 32) * rgb);
        rgb = pow(rgb, half3(4096.0 * 4 / 2610));
        return rgb;
    }

    half3 shaderDeLinearize(half3 rgb) {
        rgb = pow(max(rgb,0), half3(2610./4096 / 4));
        rgb = (half3(3424./4096) - half3(2413./4096 * 32) * rgb) / (half3(1.0) + half3(2392./4096 * 32) * rgb);
        rgb = pow(rgb, half3(2523./4096 * 128));
        return rgb;
    }

    fragment half4 displayYCCTexture(VertexOut in [[ stage_in ]],
                                      texture2d<half> lumaTexture [[ texture(0) ]],
                                      texture2d<half> chromaTexture [[ texture(1) ]],
                                      sampler textureSampler [[ sampler(0) ]],
                                      constant float3x3& yuvToBGRMatrix [[ buffer(0) ]],
                                      constant float3& colorOffset [[ buffer(1) ]],
                                      constant uchar3& leftShift [[ buffer(2) ]])
    {
        half3 ipt;
        ipt.x = lumaTexture.sample(textureSampler, in.textureCoordinate).r;
        ipt.yz = chromaTexture.sample(textureSampler, in.textureCoordinate).rg;
        half3x3 ipt2lms = half3x3{{1, 799/8192, 1681/8192}, {1, -933/8192, 1091/8192}, {1, 267/8192, -5545/8192}};
        half3x3 lms2rgb = half3x3{{3.43661, -0.79133, -0.0259499}, {-2.50645, 1.98360, -0.0989137}, {0.06984, -0.192271, 1.12486}};
        half3 lms = ipt2lms*ipt;
        lms = shaderLinearize(lms);
        half3 rgb = lms2rgb*lms;
        rgb = shaderDeLinearize(rgb);
        return half4(rgb, 1);
    }
    """

    private let renderPassDescriptor = MTLRenderPassDescriptor()
    private static let commandQueue = MetalRender.device?.makeCommandQueue()
    private static let samplerState: MTLSamplerState? = {
        guard let device = MetalRender.device else { return nil }
        let samplerDescriptor = MTLSamplerDescriptor()
        samplerDescriptor.minFilter = .linear
        samplerDescriptor.magFilter = .linear
        return device.makeSamplerState(descriptor: samplerDescriptor)
    }()

    private static let colorConversion601VideoRangeMatrixBuffer: MTLBuffer? = kvImage_YpCbCrToARGBMatrix_ITU_R_601_4.pointee.videoRange.buffer

    private static let colorConversion601FullRangeMatrixBuffer: MTLBuffer? = kvImage_YpCbCrToARGBMatrix_ITU_R_601_4.pointee.buffer

    private static let colorConversion709VideoRangeMatrixBuffer: MTLBuffer? = kvImage_YpCbCrToARGBMatrix_ITU_R_709_2.pointee.videoRange.buffer

    private static let colorConversion709FullRangeMatrixBuffer: MTLBuffer? = kvImage_YpCbCrToARGBMatrix_ITU_R_709_2.pointee.buffer

    private static let colorConversionSMPTE240MVideoRangeMatrixBuffer: MTLBuffer? = kvImage_YpCbCrToARGBMatrix_SMPTE_240M_1995.videoRange.buffer

    private static let colorConversionSMPTE240MFullRangeMatrixBuffer: MTLBuffer? = kvImage_YpCbCrToARGBMatrix_SMPTE_240M_1995.buffer

    private static let colorConversion2020VideoRangeMatrixBuffer: MTLBuffer? = kvImage_YpCbCrToARGBMatrix_ITU_R_2020.videoRange.buffer

    private static let colorConversion2020FullRangeMatrixBuffer: MTLBuffer? = kvImage_YpCbCrToARGBMatrix_ITU_R_2020.buffer

    private static let colorOffsetVideoRangeMatrixBuffer: MTLBuffer? = {
        var firstColumn = SIMD3<Float>(-16.0 / 255.0, -128.0 / 255.0, -128.0 / 255.0)
        let buffer = MetalRender.device?.makeBuffer(bytes: &firstColumn, length: MemoryLayout<SIMD3<Float>>.size)
        buffer?.label = "colorOffset"
        return buffer
    }()

    private static let colorOffsetFullRangeMatrixBuffer: MTLBuffer? = {
        var firstColumn = SIMD3<Float>(0, -128.0 / 255.0, -128.0 / 255.0)
        let buffer = MetalRender.device?.makeBuffer(bytes: &firstColumn, length: MemoryLayout<SIMD3<Float>>.size)
        buffer?.label = "colorOffset"
        return buffer
    }()

    private static let leftShiftBuffers: [MTLBuffer?] = (0 ... 7).map { shift in
        var scale = SIMD3<UInt8>(repeating: 1 << shift)
        return MetalRender.device?.makeBuffer(bytes: &scale, length: MemoryLayout<SIMD3<UInt8>>.size)
    }

    private static let textureLabels = ["texture0", "texture1", "texture2"]

    // The completion handler only extends the lifetime of these resources.
    private struct FrameResources: @unchecked Sendable {
        let pixelBuffer: PixelBufferProtocol
        let textures: [MTLTexture]
    }

    @MainActor
    func clear(drawable: CAMetalDrawable) -> Bool {
        renderPassDescriptor.colorAttachments[0].clearColor = MTLClearColor(red: 0, green: 0, blue: 0, alpha: 0)
        renderPassDescriptor.colorAttachments[0].loadAction = .clear
        // Clear the drawable being presented, not whatever texture the last
        // draw left attached (or none at all).
        renderPassDescriptor.colorAttachments[0].texture = drawable.texture
        defer {
            // Do not keep the drawable's texture alive past this pass: holding
            // it starves CAMetalLayer's small drawable pool.
            renderPassDescriptor.colorAttachments[0].texture = nil
        }
        guard let commandBuffer = Self.commandQueue?.makeCommandBuffer(),
              let encoder = commandBuffer.makeRenderCommandEncoder(descriptor: renderPassDescriptor)
        else {
            return false
        }
        encoder.endEncoding()
        return submit(commandBuffer, drawable: drawable)
    }

    @MainActor
    func draw(pixelBuffer: PixelBufferProtocol, display: DisplayEnum = .plane, drawable: CAMetalDrawable) -> Bool {
        let inputTextures = pixelBuffer.textures()
        renderPassDescriptor.colorAttachments[0].texture = drawable.texture
        defer {
            renderPassDescriptor.colorAttachments[0].texture = nil
        }
        guard !inputTextures.isEmpty, inputTextures.count == pixelBuffer.planeCount,
              let state = display.pipeline(planeCount: pixelBuffer.planeCount, bitDepth: pixelBuffer.bitDepth),
              let commandBuffer = Self.commandQueue?.makeCommandBuffer(),
              let encoder = commandBuffer.makeRenderCommandEncoder(descriptor: renderPassDescriptor)
        else {
            return false
        }
        encoder.setRenderPipelineState(state)
        guard pixelBuffer.planeCount == 1 || setYUVFragmentInputs(pixelBuffer: pixelBuffer, encoder: encoder) else {
            encoder.endEncoding()
            return false
        }
        encoder.pushDebugGroup("RenderFrame")
        for (index, texture) in inputTextures.enumerated() {
            texture.label = index < Self.textureLabels.count ? Self.textureLabels[index] : "texture\(index)"
            encoder.setFragmentTexture(texture, index: index)
        }
        display.set(encoder: encoder)
        encoder.popDebugGroup()
        encoder.endEncoding()
        commandBuffer.addCompletedHandler { [resources = FrameResources(pixelBuffer: pixelBuffer, textures: inputTextures)] _ in
            withExtendedLifetime(resources) {}
        }
        return submit(commandBuffer, drawable: drawable)
    }

    @MainActor
    private func submit(_ commandBuffer: MTLCommandBuffer, drawable: CAMetalDrawable) -> Bool {
        // Linearize the commit against invalidation without locking while
        // preparing the render pass or acquiring the drawable.
        invalidation.withLock { invalidated in
            guard !invalidated else { return false }
            commandBuffer.present(drawable)
            commandBuffer.commit()
            return true
        }
    }

    private func setYUVFragmentInputs(pixelBuffer: PixelBufferProtocol, encoder: MTLRenderCommandEncoder) -> Bool {
        let buffer: MTLBuffer?
        let yCbCrMatrix = pixelBuffer.resolvedYCbCrMatrix
        let isFullRangeVideo = pixelBuffer.isFullRangeVideo
        if yCbCrMatrix == kCVImageBufferYCbCrMatrix_ITU_R_709_2 {
            buffer = isFullRangeVideo ? Self.colorConversion709FullRangeMatrixBuffer : Self.colorConversion709VideoRangeMatrixBuffer
        } else if yCbCrMatrix == kCVImageBufferYCbCrMatrix_SMPTE_240M_1995 {
            buffer = isFullRangeVideo ? Self.colorConversionSMPTE240MFullRangeMatrixBuffer : Self.colorConversionSMPTE240MVideoRangeMatrixBuffer
        } else if yCbCrMatrix == kCVImageBufferYCbCrMatrix_ITU_R_2020 {
            buffer = isFullRangeVideo ? Self.colorConversion2020FullRangeMatrixBuffer : Self.colorConversion2020VideoRangeMatrixBuffer
        } else {
            buffer = isFullRangeVideo ? Self.colorConversion601FullRangeMatrixBuffer : Self.colorConversion601VideoRangeMatrixBuffer
        }
        let colorOffset = isFullRangeVideo ? Self.colorOffsetFullRangeMatrixBuffer : Self.colorOffsetVideoRangeMatrixBuffer
        let shift = min(Int(pixelBuffer.leftShift), Self.leftShiftBuffers.count - 1)
        guard let buffer, let colorOffset, let leftShift = Self.leftShiftBuffers[shift], let samplerState = Self.samplerState else {
            return false
        }
        encoder.setFragmentSamplerState(samplerState, index: 0)
        encoder.setFragmentBuffer(buffer, offset: 0, index: 0)
        encoder.setFragmentBuffer(colorOffset, offset: 0, index: 1)
        encoder.setFragmentBuffer(leftShift, offset: 0, index: 2)
        return true
    }

    static func makePipelineState(fragmentFunction: String, isSphere: Bool = false, bitDepth: Int32 = 8) -> MTLRenderPipelineState? {
        guard let library,
              let vertex = library.makeFunction(name: isSphere ? "mapSphereTexture" : "mapTexture"),
              let fragment = library.makeFunction(name: fragmentFunction) else { return nil }
        let descriptor = MTLRenderPipelineDescriptor()
        descriptor.colorAttachments[0].pixelFormat = KSOptions.colorPixelFormat(bitDepth: bitDepth)
        descriptor.vertexFunction = vertex
        descriptor.fragmentFunction = fragment
        let vertexDescriptor = MTLVertexDescriptor()
        vertexDescriptor.attributes[0].format = .float4
        vertexDescriptor.attributes[0].bufferIndex = 0
        vertexDescriptor.attributes[0].offset = 0
        vertexDescriptor.attributes[1].format = .float2
        vertexDescriptor.attributes[1].bufferIndex = 1
        vertexDescriptor.attributes[1].offset = 0
        vertexDescriptor.layouts[0].stride = MemoryLayout<simd_float4>.stride
        vertexDescriptor.layouts[1].stride = MemoryLayout<simd_float2>.stride
        descriptor.vertexDescriptor = vertexDescriptor
        return try? library.device.makeRenderPipelineState(descriptor: descriptor)
    }

    static func texture(pixelBuffer: CVPixelBuffer) -> [MTLTexture] {
        guard let device else {
            return []
        }
        guard let iosurface = CVPixelBufferGetIOSurface(pixelBuffer)?.takeUnretainedValue() else {
            return []
        }
        let planeCount = pixelBuffer.planeCount
        let formats = KSOptions.pixelFormat(planeCount: planeCount, bitDepth: pixelBuffer.bitDepth)
        guard formats.count == planeCount else { return [] }
        let supportsSwizzle = device.supportsFamily(.mac2)
        return formats.indices.compactMap { index in
            let width = pixelBuffer.widthOfPlane(at: index)
            let height = pixelBuffer.heightOfPlane(at: index)
            guard device.supportsLinearTextureSize(width: width, height: height) else { return nil }
            let descriptor = MTLTextureDescriptor.texture2DDescriptor(pixelFormat: .r8Unorm, width: width, height: height, mipmapped: false)
            switch CVPixelBufferGetPixelFormatType(pixelBuffer) {
            case kCVPixelFormatType_32ARGB:
                descriptor.pixelFormat = .rgba8Unorm
                if supportsSwizzle {
                    descriptor.swizzle = MTLTextureSwizzleChannels(red: .green, green: .blue, blue: .alpha, alpha: .red)
                }
            case kCVPixelFormatType_32RGBA:
                descriptor.pixelFormat = .rgba8Unorm
            case kCVPixelFormatType_32ABGR:
                descriptor.pixelFormat = .rgba8Unorm
                if supportsSwizzle {
                    descriptor.swizzle = MTLTextureSwizzleChannels(red: .alpha, green: .blue, blue: .green, alpha: .red)
                }
            case kCVPixelFormatType_OneComponent8:
                descriptor.pixelFormat = .r8Unorm
                if supportsSwizzle {
                    descriptor.swizzle = MTLTextureSwizzleChannels(red: .red, green: .red, blue: .red, alpha: .one)
                }
            default:
                descriptor.pixelFormat = formats[index]
            }
            return device.makeTexture(descriptor: descriptor, iosurface: iosurface, plane: index)
        }
    }

    static func textures(formats: [MTLPixelFormat], widths: [Int], heights: [Int], buffers: [MTLBuffer?], lineSizes: [Int]) -> [MTLTexture] {
        guard widths.count >= formats.count, heights.count >= formats.count,
              buffers.count >= formats.count, lineSizes.count >= formats.count else { return [] }
        let descriptor = MTLTextureDescriptor.texture2DDescriptor(pixelFormat: .r8Unorm, width: 1, height: 1, mipmapped: false)
        return formats.indices.compactMap { i in
            let format = formats[i]
            let width = widths[i]
            let height = heights[i]
            let stride = lineSizes[i]
            guard let buffer = buffers[i],
                  buffer.device.supportsLinearTextureSize(width: width, height: height),
                  let rowBytes = format.linearTextureRowBytes(width: width), stride >= rowBytes else { return nil }
            let alignment = buffer.device.minimumLinearTextureAlignment(for: format)
            guard alignment > 0, stride % alignment == 0, height <= buffer.length / stride else { return nil }
            descriptor.pixelFormat = format
            descriptor.width = width
            descriptor.height = height
            descriptor.storageMode = buffer.storageMode
            return buffer.makeTexture(descriptor: descriptor, offset: 0, bytesPerRow: stride)
        }
    }
}

extension MTLPixelFormat {
    func linearTextureRowBytes(width: Int) -> Int? {
        guard width > 0 else { return nil }
        let bytesPerPixel: Int
        switch self {
        case .rgba16Float: bytesPerPixel = 8
        case .bgr10a2Unorm, .bgra8Unorm, .rg16Unorm: bytesPerPixel = 4
        case .r16Unorm, .rg8Unorm: bytesPerPixel = 2
        case .r8Unorm: bytesPerPixel = 1
        default: return nil
        }
        let (rowBytes, overflow) = width.multipliedReportingOverflow(by: bytesPerPixel)
        return overflow ? nil : rowBytes
    }
}

extension MTLDevice {
    func supportsLinearTextureSize(width: Int, height: Int) -> Bool {
        #if compiler(>=6.2)
        if #available(macOS 26.0, iOS 26.0, tvOS 26.0, visionOS 26.0, *), supportsFamily(.apple10) {
            return (1 ... 32_768).contains(width) && (1 ... 32_768).contains(height)
        }
        #endif
        #if os(macOS)
        let limit = 16_384
        #else
        let limit = supportsFamily(.apple3) ? 16_384 : 8_192
        #endif
        return (1 ... limit).contains(width) && (1 ... limit).contains(height)
    }
}

// swiftlint:disable identifier_name
// private let kvImage_YpCbCrToARGBMatrix_ITU_R_601_4 = vImage_YpCbCrToARGBMatrix(Kr: 0.299, Kb: 0.114)
// private let kvImage_YpCbCrToARGBMatrix_ITU_R_709_2 = vImage_YpCbCrToARGBMatrix(Kr: 0.2126, Kb: 0.0722)
private let kvImage_YpCbCrToARGBMatrix_SMPTE_240M_1995 = vImage_YpCbCrToARGBMatrix(Kr: 0.212, Kb: 0.087)
private let kvImage_YpCbCrToARGBMatrix_ITU_R_2020 = vImage_YpCbCrToARGBMatrix(Kr: 0.2627, Kb: 0.0593)
extension vImage_YpCbCrToARGBMatrix {
    /**
     https://en.wikipedia.org/wiki/YCbCr
     @textblock
            | R |    | 1    0                                                            2-2Kr |   | Y' |
            | G | = | 1   -Kb * (2 - 2 * Kb) / Kg   -Kr * (2 - 2 * Kr) / Kg |  | Cb |
            | B |    | 1   2 - 2 * Kb                                                     0  |  | Cr |
     @/textblock
     */
    init(Kr: Float, Kb: Float) {
        let Kg = 1 - Kr - Kb
        self.init(Yp: 1, Cr_R: 2 - 2 * Kr, Cr_G: -Kr * (2 - 2 * Kr) / Kg, Cb_G: -Kb * (2 - 2 * Kb) / Kg, Cb_B: 2 - 2 * Kb)
    }

    var videoRange: vImage_YpCbCrToARGBMatrix {
        vImage_YpCbCrToARGBMatrix(Yp: 255 / 219 * Yp, Cr_R: 255 / 224 * Cr_R, Cr_G: 255 / 224 * Cr_G, Cb_G: 255 / 224 * Cb_G, Cb_B: 255 / 224 * Cb_B)
    }

    var buffer: MTLBuffer? {
        var matrix = simd_float3x3([Yp, Yp, Yp], [0.0, Cb_G, Cb_B], [Cr_R, Cr_G, 0.0])
        let buffer = MetalRender.device?.makeBuffer(bytes: &matrix, length: MemoryLayout<simd_float3x3>.size)
        buffer?.label = "colorConversionMatrix"
        return buffer
    }
}

// swiftlint:enable identifier_name
