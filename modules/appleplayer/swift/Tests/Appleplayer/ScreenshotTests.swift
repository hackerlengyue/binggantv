import CoreGraphics
import Foundation
import Testing
@testable import Appleplayer

struct ScreenshotTests {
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
