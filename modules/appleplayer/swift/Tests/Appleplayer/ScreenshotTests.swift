import CoreGraphics
import CoreVideo
import Foundation
import KSPlayer
import QuartzCore
import Testing
@testable import Appleplayer

struct ScreenshotTests {
    @Test func converts10BitBiPlanarPixelBuffer() async throws {
        var buffer: CVPixelBuffer?
        let status = CVPixelBufferCreate(
            nil, 32, 24, kCVPixelFormatType_420YpCbCr10BiPlanarVideoRange,
            [kCVPixelBufferIOSurfacePropertiesKey as String: [:]] as CFDictionary, &buffer
        )
        try #require(status == kCVReturnSuccess)
        let pixelBuffer = try #require(buffer)
        try #require(CVPixelBufferLockBaseAddress(pixelBuffer, []) == kCVReturnSuccess)
        do {
            defer { CVPixelBufferUnlockBaseAddress(pixelBuffer, []) }
            for plane in 0..<CVPixelBufferGetPlaneCount(pixelBuffer) {
                let base = try #require(CVPixelBufferGetBaseAddressOfPlane(pixelBuffer, plane))
                let size = CVPixelBufferGetBytesPerRowOfPlane(pixelBuffer, plane)
                    * CVPixelBufferGetHeightOfPlane(pixelBuffer, plane)
                // Mid-gray luma and neutral chroma in the high 10 bits.
                base.initializeMemory(as: UInt16.self, repeating: 512 << 6, count: size / 2)
            }
        }
        let image = try #require(pixelBuffer.cgImage())
        #expect(image.width == 32)
        #expect(image.height == 24)
    }

    @Test @MainActor func keepsVideoTransformAcrossLayoutAndBackingChanges() throws {
        let view = ApplePlayerView(frame: CGRect(x: 0, y: 0, width: 640, height: 360))
        view.setVideoTransform(rotateDeg: 90, flipH: true, flipV: false, zoom: 1.25)
        let host = try #require(view.subviews.compactMap { $0 as? VideoHostView }.first)
        let layer = try #require(host.layer)
        let expected = layer.transform
        #expect(!CATransform3DIsIdentity(expected))

        layer.transform = CATransform3DIdentity
        host.layout()
        #expect(CATransform3DEqualToTransform(layer.transform, expected))

        layer.transform = CATransform3DIdentity
        host.viewDidChangeBackingProperties()
        #expect(CATransform3DEqualToTransform(layer.transform, expected))

        layer.transform = CATransform3DIdentity
        view.viewDidChangeBackingProperties()
        #expect(CATransform3DEqualToTransform(layer.transform, expected))

        layer.transform = CATransform3DIdentity
        view.layout()
        #expect(CATransform3DEqualToTransform(layer.transform, expected))
    }

    private static func makeTestCGImage(width: Int = 16, height: Int = 12) throws -> CGImage {
        let colorSpace = CGColorSpaceCreateDeviceRGB()
        guard let ctx = CGContext(
            data: nil,
            width: width,
            height: height,
            bitsPerComponent: 8,
            bytesPerRow: width * 4,
            space: colorSpace,
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ) else {
            throw NSError(domain: "ScreenshotTests", code: 1)
        }
        ctx.setFillColor(red: 0.2, green: 0.5, blue: 0.9, alpha: 1.0)
        ctx.fill(CGRect(x: 0, y: 0, width: width, height: height))
        guard let image = ctx.makeImage() else {
            throw NSError(domain: "ScreenshotTests", code: 2)
        }
        return image
    }

    @Test func testWriteScreenshotPNGCreatesValidFileAndParentDir() throws {
        let img = try Self.makeTestCGImage()
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-test-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }

        let target = base.appendingPathComponent("nested/frame.png")
        try ApplePlayerView.writeScreenshotPNG(cgImage: img, to: target.path)

        let data = try Data(contentsOf: target)
        #expect(data.count > 8)
        let pngSig: [UInt8] = [0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]
        #expect(Array(data.prefix(8)) == pngSig)
    }

    @Test func testWriteScreenshotPNGRejectsEmptyPath() throws {
        let img = try Self.makeTestCGImage()
        #expect(throws: Error.self) {
            try ApplePlayerView.writeScreenshotPNG(cgImage: img, to: "   ")
        }
    }

    @Test @MainActor func testCancelledWriterLeavesNoScreenshotOrStagingFiles() async throws {
        let img = try Self.makeTestCGImage()
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-test-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: false)

        let target = base.appendingPathComponent("frame.png")
        let task = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            try ApplePlayerView.writeScreenshotPNG(cgImage: img, to: target.path, createParent: false)
        }
        await #expect(throws: CancellationError.self) {
            try await task.value
        }
        #expect(try FileManager.default.contentsOfDirectory(atPath: base.path).isEmpty)
    }

    @Test func testWriterPreservesAnExistingScreenshot() throws {
        let img = try Self.makeTestCGImage()
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-test-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }
        let target = base.appendingPathComponent("frame.png")
        try ApplePlayerView.writeScreenshotPNG(cgImage: img, to: target.path)
        let original = try Data(contentsOf: target)
        let replacement = try Self.makeTestCGImage(width: 1, height: 1)

        #expect(throws: Error.self) {
            try ApplePlayerView.writeScreenshotPNG(cgImage: replacement, to: target.path)
        }
        #expect(try Data(contentsOf: target) == original)
        #expect(try FileManager.default.contentsOfDirectory(atPath: base.path) == ["frame.png"])
    }

    @Test @MainActor func testCaptureScreenshotFailsWhenIdleOrClosed() async throws {
        let view = ApplePlayerView(frame: .zero)
        let tmp = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-idle-\(UUID().uuidString).png")
        defer { try? FileManager.default.removeItem(at: tmp) }

        do {
            try await view.captureScreenshot(outputPath: tmp.path)
            Issue.record("expected idle captureScreenshot to throw")
        } catch {
            // Expected: no active player layer yet.
        }

        try view.close()
        do {
            try await view.captureScreenshot(outputPath: tmp.path)
            Issue.record("expected closed captureScreenshot to throw")
        } catch {
            // Expected: closed native view rejects capture.
        }
    }
}
