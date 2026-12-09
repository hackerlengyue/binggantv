//
//  DisplayModel.swift
//  KSPlayer
//
//  Created by kintan on 2020/1/11.
//

import Foundation
import Metal
import simd

extension DisplayEnum {
    private static var planeDisplay = PlaneDisplayModel()

    func set(encoder: MTLRenderCommandEncoder) {
        DisplayEnum.planeDisplay.set(encoder: encoder)
    }

    func pipeline(planeCount: Int, bitDepth: Int32) -> MTLRenderPipelineState? {
        DisplayEnum.planeDisplay.pipeline(planeCount: planeCount, bitDepth: bitDepth)
    }
}

private class PlaneDisplayModel {
    private lazy var yuv = MetalRender.makePipelineState(fragmentFunction: "displayYUVTexture")
    private lazy var yuvp010LE = MetalRender.makePipelineState(fragmentFunction: "displayYUVTexture", bitDepth: 10)
    private lazy var yuvp010LEHighDepth = MetalRender.makePipelineState(fragmentFunction: "displayYUVTexture", bitDepth: 16)
    private lazy var nv12 = MetalRender.makePipelineState(fragmentFunction: "displayNV12Texture")
    private lazy var p010LE = MetalRender.makePipelineState(fragmentFunction: "displayNV12Texture", bitDepth: 10)
    private lazy var p010LEHighDepth = MetalRender.makePipelineState(fragmentFunction: "displayNV12Texture", bitDepth: 16)
    private lazy var bgra = MetalRender.makePipelineState(fragmentFunction: "displayTexture")
    private lazy var bgra10 = MetalRender.makePipelineState(fragmentFunction: "displayTexture", bitDepth: 10)
    private lazy var bgra16 = MetalRender.makePipelineState(fragmentFunction: "displayTexture", bitDepth: 16)
    let indexCount: Int
    let indexType = MTLIndexType.uint16
    let primitiveType = MTLPrimitiveType.triangleStrip
    let indexBuffer: MTLBuffer?
    let posBuffer: MTLBuffer?
    let uvBuffer: MTLBuffer?

    fileprivate init() {
        let (indices, positions, uvs) = PlaneDisplayModel.genSphere()
        let device = MetalRender.device
        indexCount = indices.count
        indexBuffer = device?.makeBuffer(bytes: indices, length: MemoryLayout<UInt16>.size * indexCount)
        posBuffer = device?.makeBuffer(bytes: positions, length: MemoryLayout<simd_float4>.size * positions.count)
        uvBuffer = device?.makeBuffer(bytes: uvs, length: MemoryLayout<simd_float2>.size * uvs.count)
    }

    private static func genSphere() -> ([UInt16], [simd_float4], [simd_float2]) {
        let indices: [UInt16] = [0, 1, 2, 3]
        let positions: [simd_float4] = [
            [-1.0, -1.0, 0.0, 1.0],
            [-1.0, 1.0, 0.0, 1.0],
            [1.0, -1.0, 0.0, 1.0],
            [1.0, 1.0, 0.0, 1.0],
        ]
        let uvs: [simd_float2] = [
            [0.0, 1.0],
            [0.0, 0.0],
            [1.0, 1.0],
            [1.0, 0.0],
        ]
        return (indices, positions, uvs)
    }

    func set(encoder: MTLRenderCommandEncoder) {
        guard let indexBuffer, let posBuffer, let uvBuffer else { return }
        encoder.setFrontFacing(.clockwise)
        encoder.setVertexBuffer(posBuffer, offset: 0, index: 0)
        encoder.setVertexBuffer(uvBuffer, offset: 0, index: 1)
        encoder.drawIndexedPrimitives(type: primitiveType, indexCount: indexCount, indexType: indexType, indexBuffer: indexBuffer, indexBufferOffset: 0)
    }

    func pipeline(planeCount: Int, bitDepth: Int32) -> MTLRenderPipelineState? {
        switch (planeCount, bitDepth) {
        case (3, 11...):
            return yuvp010LEHighDepth
        case (3, 9 ... 10):
            return yuvp010LE
        case (3, _):
            return yuv
        case (2, 11...):
            return p010LEHighDepth
        case (2, 9 ... 10):
            return p010LE
        case (2, _):
            return nv12
        case (_, 11...):
            return bgra16
        case (_, 9 ... 10):
            return bgra10
        default:
            return bgra
        }
    }
}
