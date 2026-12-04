import CoreGraphics
import CoreVideo
import Darwin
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

    @Test(arguments: [ENOTSUP, EOPNOTSUPP, EXDEV, EPERM])
    func testWriteScreenshotPNGFallsBackWhenHardLinksUnsupported(errnoCode: Int32) throws {
        let img = try Self.makeTestCGImage(width: 24, height: 16)
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-fallback-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)

        // Direct POSIX error (e.g. ENOTSUP / EOPNOTSUPP / EXDEV / EPERM on exFAT/FAT32/SMB)
        let target = base.appendingPathComponent("frame-posix.png")
        try ApplePlayerView.writeScreenshotPNG(cgImage: img, to: target.path, createParent: false) { _, _ in
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(errnoCode))
        }
        let data = try Data(contentsOf: target)
        #expect(data.count > 8)
        let pngSig: [UInt8] = [0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]
        #expect(Array(data.prefix(8)) == pngSig)

        // Cocoa-wrapped error carrying underlying POSIX errno, matching FileManager.linkItem
        let wrappedTarget = base.appendingPathComponent("frame-cocoa.png")
        try ApplePlayerView.writeScreenshotPNG(cgImage: img, to: wrappedTarget.path, createParent: false) { _, _ in
            let underlying = NSError(domain: NSPOSIXErrorDomain, code: Int(errnoCode))
            throw NSError(
                domain: NSCocoaErrorDomain,
                code: NSFileWriteUnknownError,
                userInfo: [NSUnderlyingErrorKey: underlying]
            )
        }
        let wrappedData = try Data(contentsOf: wrappedTarget)
        #expect(wrappedData == data)

        // Staging directories must be cleaned up.
        let entries = try FileManager.default.contentsOfDirectory(atPath: base.path).sorted()
        #expect(entries == ["frame-cocoa.png", "frame-posix.png"])
    }

    @Test(arguments: [ENOTSUP, EOPNOTSUPP])
    func testHardLinkFallbackRejectsExistingDestinationAndSymlinksWithoutClobbering(errnoCode: Int32) throws {
        let img = try Self.makeTestCGImage(width: 16, height: 12)
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-noclobber-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)

        // Existing regular file must be rejected with EEXIST and remain untouched.
        let existing = base.appendingPathComponent("existing.png")
        let sentinel = Data("existing-screenshot-bytes".utf8)
        try sentinel.write(to: existing)

        do {
            try ApplePlayerView.writeScreenshotPNG(cgImage: img, to: existing.path, createParent: false) { _, _ in
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errnoCode))
            }
            Issue.record("expected fallback publish to reject existing destination with EEXIST")
        } catch let error as NSError {
            #expect(error.domain == NSPOSIXErrorDomain)
            #expect(error.code == Int(EEXIST))
        }
        #expect(try Data(contentsOf: existing) == sentinel)

        // Dangling symlink must be rejected with EEXIST and never followed.
        let danglingTarget = base.appendingPathComponent("outside.png")
        let symlink = base.appendingPathComponent("link.png")
        try FileManager.default.createSymbolicLink(at: symlink, withDestinationURL: danglingTarget)

        do {
            try ApplePlayerView.writeScreenshotPNG(cgImage: img, to: symlink.path, createParent: false) { _, _ in
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errnoCode))
            }
            Issue.record("expected fallback publish to reject symlink destination with EEXIST")
        } catch let error as NSError {
            #expect(error.domain == NSPOSIXErrorDomain)
            #expect(error.code == Int(EEXIST))
        }
        #expect(!FileManager.default.fileExists(atPath: danglingTarget.path))

        let entries = try FileManager.default.contentsOfDirectory(atPath: base.path).sorted()
        #expect(entries == ["existing.png", "link.png"])
    }

    @Test func testRenameExclPublishesAtomicallyWithZeroPartialPNGExposure() throws {
        let img = try Self.makeTestCGImage(width: 24, height: 16)
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-rename-excl-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)

        let target = base.appendingPathComponent("atomic.png")
        var renameObserved = false
        let pngSig: [UInt8] = [0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]
        try ApplePlayerView.writeScreenshotPNG(
            cgImage: img,
            to: target.path,
            createParent: false,
            linkItem: { _, _ in
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP))
            },
            renameExclusive: { sourceDirFD, sourceName, destDirFD, destName in
                renameObserved = true
                // Before the atomic renameatx_np(..., RENAME_EXCL), destination
                // must NOT exist (zero partial PNG exposed), sourceDirFD must
                // point to a private 0700 directory, and staged file must
                // already contain a complete valid PNG.
                #expect(!FileManager.default.fileExists(atPath: target.path))
                var dirStat = stat()
                #expect(Darwin.fstat(sourceDirFD, &dirStat) == 0)
                #expect((dirStat.st_mode & S_IFMT) == S_IFDIR)
                #expect((dirStat.st_mode & 0o777) == 0o700)
                let stagedFD = Darwin.openat(sourceDirFD, sourceName, O_RDONLY | O_NOFOLLOW | O_CLOEXEC)
                #expect(stagedFD >= 0)
                if stagedFD >= 0 {
                    defer { _ = Darwin.close(stagedFD) }
                    var head = [UInt8](repeating: 0, count: 16)
                    let n = head.withUnsafeMutableBytes { raw -> Int in
                        guard let base = raw.baseAddress else { return 0 }
                        return Darwin.read(stagedFD, base, raw.count)
                    }
                    #expect(n > 8)
                    #expect(Array(head.prefix(8)) == pngSig)
                }
                return ApplePlayerView.defaultRenameExclusive(
                    sourceDirFD: sourceDirFD,
                    sourceName: sourceName,
                    destDirFD: destDirFD,
                    destName: destName
                )
            }
        )

        #expect(renameObserved)
        let published = try Data(contentsOf: target)
        #expect(published.count > 8)
        #expect(Array(published.prefix(8)) == pngSig)
        let entries = try FileManager.default.contentsOfDirectory(atPath: base.path).sorted()
        #expect(entries == ["atomic.png"])
    }

    @Test func testRenameExclIgnoresStageDirSymlinkSwapInNonStickyParent() throws {
        let img = try Self.makeTestCGImage(width: 24, height: 16)
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-swap-\(UUID().uuidString)")
        let decoyDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-decoy-\(UUID().uuidString)")
        defer {
            try? FileManager.default.removeItem(at: base)
            try? FileManager.default.removeItem(at: decoyDir)
        }
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: decoyDir, withIntermediateDirectories: true)
        let decoyPayload = Data("attacker-decoy-bytes".utf8)
        let decoyFrame = decoyDir.appendingPathComponent("frame.png")
        try decoyPayload.write(to: decoyFrame)

        let target = base.appendingPathComponent("safe.png")
        let pngSig: [UInt8] = [0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]
        var swappedName: String?

        try ApplePlayerView.writeScreenshotPNG(
            cgImage: img,
            to: target.path,
            createParent: false,
            linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
            renameExclusive: { sourceDirFD, sourceName, destDirFD, destName in
                // Simulate an attacker swapping `.kankan-tmp-*` in the writable
                // parent directory with a symlink pointing to `decoyDir`.
                if let stageName = (try? FileManager.default.contentsOfDirectory(atPath: base.path))?
                    .first(where: { $0.hasPrefix(".kankan-tmp-") })
                {
                    swappedName = stageName
                    let stagePath = base.appendingPathComponent(stageName)
                    let displaced = base.appendingPathComponent("displaced-stage")
                    try? FileManager.default.moveItem(at: stagePath, to: displaced)
                    try? FileManager.default.createSymbolicLink(at: stagePath, withDestinationURL: decoyDir)
                }
                return ApplePlayerView.defaultRenameExclusive(
                    sourceDirFD: sourceDirFD,
                    sourceName: sourceName,
                    destDirFD: destDirFD,
                    destName: destName
                )
            }
        )

        #expect(swappedName != nil)
        let published = try Data(contentsOf: target)
        #expect(published.count > 8)
        #expect(Array(published.prefix(8)) == pngSig, "FD-anchored renameatx_np must publish our staged PNG, never the symlink decoy")
        #expect(try Data(contentsOf: decoyFrame) == decoyPayload, "Decoy target must remain completely untouched")
    }

    @Test func testRenameExclVerifiesStageDirOwnershipAndPermissions() throws {
        let img = try Self.makeTestCGImage(width: 24, height: 16)
        let pngSig: [UInt8] = [0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]

        // 1. Foreign-owned stage directory must throw EPERM without unlinking
        //    the directory or publishing a screenshot.
        let foreignBase = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-foreign-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: foreignBase) }
        try FileManager.default.createDirectory(at: foreignBase, withIntermediateDirectories: true)
        let foreignTarget = foreignBase.appendingPathComponent("blocked.png")
        var renameCalledForForeign = false
        do {
            try ApplePlayerView.writeScreenshotPNG(
                cgImage: img,
                to: foreignTarget.path,
                createParent: false,
                linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
                renameExclusive: { _, _, _, _ in
                    renameCalledForForeign = true
                    return 0
                },
                statStageDir: { fd, out in
                    let rc = Darwin.fstat(fd, out)
                    if rc == 0 {
                        out.pointee.st_uid = Darwin.geteuid() &+ 1
                        out.pointee.st_mode = mode_t(S_IFDIR | 0o700)
                    }
                    return rc
                }
            )
            Issue.record("expected EPERM for foreign-owned staging directory")
        } catch let error as NSError {
            #expect(error.domain == NSPOSIXErrorDomain)
            #expect(error.code == Int(EPERM))
        }
        #expect(!renameCalledForForeign)
        #expect(!FileManager.default.fileExists(atPath: foreignTarget.path))
        let foreignEntries = try FileManager.default.contentsOfDirectory(atPath: foreignBase.path)
        #expect(foreignEntries.contains(where: { $0.hasPrefix(".kankan-tmp-") }), "Foreign-owned directory must not be unlinked")

        // 2. Owner-matched directory with non-0700 permissions (e.g. FAT32/exFAT
        //    reporting 0755) must clean up its empty staging directory, skip
        //    renameatx_np, and fall back safely to copyScreenshotFileExclusively.
        let looseBase = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-loose-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: looseBase) }
        try FileManager.default.createDirectory(at: looseBase, withIntermediateDirectories: true)
        let looseTarget = looseBase.appendingPathComponent("fallback.png")
        var renameCalledForLoose = false
        try ApplePlayerView.writeScreenshotPNG(
            cgImage: img,
            to: looseTarget.path,
            createParent: false,
            linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
            renameExclusive: { _, _, _, _ in
                renameCalledForLoose = true
                return 0
            },
            statStageDir: { fd, out in
                let rc = Darwin.fstat(fd, out)
                if rc == 0 {
                    out.pointee.st_uid = Darwin.geteuid()
                    out.pointee.st_mode = mode_t(S_IFDIR | 0o755)
                }
                return rc
            }
        )
        #expect(!renameCalledForLoose)
        let fallbackData = try Data(contentsOf: looseTarget)
        #expect(fallbackData.count > 8)
        #expect(Array(fallbackData.prefix(8)) == pngSig)
        let looseEntries = try FileManager.default.contentsOfDirectory(atPath: looseBase.path).sorted()
        #expect(looseEntries == ["fallback.png"])

        // 3. Real inherited macOS ACL on a local APFS parent directory grants
        //    non-owners search/add_file/delete_child even when `mkdirat` sets
        //    mode `0700`: `defaultStageDirIsStrictlyPrivate` must detect the
        //    extended ACL on `stageDirFD`, clean up the empty staging dir,
        //    skip `renameatx_np`, and fall back to `copyScreenshotFileExclusively`.
        let aclBase = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-acl-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: aclBase) }
        try FileManager.default.createDirectory(at: aclBase, withIntermediateDirectories: true)
        let chmodProc = Process()
        chmodProc.executableURL = URL(fileURLWithPath: "/bin/chmod")
        chmodProc.arguments = ["+a", "everyone allow list,search,add_file,delete_child,directory_inherit", aclBase.path]
        try chmodProc.run()
        chmodProc.waitUntilExit()
        try #require(chmodProc.terminationStatus == 0)

        let aclTarget = aclBase.appendingPathComponent("acl-fallback.png")
        var renameCalledForACL = false
        try ApplePlayerView.writeScreenshotPNG(
            cgImage: img,
            to: aclTarget.path,
            createParent: false,
            linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
            renameExclusive: { _, _, _, _ in
                renameCalledForACL = true
                return 0
            }
        )
        #expect(!renameCalledForACL, "Inherited ACL on 0700 staging dir must bypass renameatx_np and fall back to O_EXCL copy")
        let aclData = try Data(contentsOf: aclTarget)
        #expect(aclData.count > 8)
        #expect(Array(aclData.prefix(8)) == pngSig)
        let aclEntries = try FileManager.default.contentsOfDirectory(atPath: aclBase.path).sorted()
        #expect(aclEntries == ["acl-fallback.png"])

        // 4. When strict privacy cannot be proven (e.g. non-local mount or
        //    unreadable/ENOTSUP ACL via `verifyStageDirPrivate == false`),
        //    clean up the empty staging dir and fall back to `O_EXCL` copy.
        let unverifiedBase = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-unverified-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: unverifiedBase) }
        try FileManager.default.createDirectory(at: unverifiedBase, withIntermediateDirectories: true)
        let unverifiedTarget = unverifiedBase.appendingPathComponent("unverified-fallback.png")
        var renameCalledForUnverified = false
        var verifiedFD: Int32 = -1
        try ApplePlayerView.writeScreenshotPNG(
            cgImage: img,
            to: unverifiedTarget.path,
            createParent: false,
            linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
            renameExclusive: { _, _, _, _ in
                renameCalledForUnverified = true
                return 0
            },
            verifyStageDirPrivate: { fd in
                verifiedFD = fd
                return false
            }
        )
        #expect(verifiedFD >= 0)
        #expect(!renameCalledForUnverified)
        let unverifiedData = try Data(contentsOf: unverifiedTarget)
        #expect(unverifiedData.count > 8)
        #expect(Array(unverifiedData.prefix(8)) == pngSig)
        let unverifiedEntries = try FileManager.default.contentsOfDirectory(atPath: unverifiedBase.path).sorted()
        #expect(unverifiedEntries == ["unverified-fallback.png"])
    }

    @Test func testStageDirMountFlagsRejectNonLocalAndIgnoreOwnership() {
        #expect(ApplePlayerView.stageDirMountFlagsAllowPrivateStaging(UInt32(MNT_LOCAL)))
        #expect(!ApplePlayerView.stageDirMountFlagsAllowPrivateStaging(UInt32(MNT_LOCAL) | UInt32(MNT_IGNORE_OWNERSHIP)))
        #expect(!ApplePlayerView.stageDirMountFlagsAllowPrivateStaging(0))
        #expect(!ApplePlayerView.stageDirMountFlagsAllowPrivateStaging(UInt32(MNT_IGNORE_OWNERSHIP)))
    }

    @Test(arguments: [true, false])
    func testFallbackPreservesExistingFileAndSymlinkAcrossRenameExclAndDirectPaths(useRenameExcl: Bool) throws {
        let img = try Self.makeTestCGImage(width: 16, height: 12)
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-eexist-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)

        let renameFn: (Int32, String, Int32, String) -> Int32 = useRenameExcl
            ? ApplePlayerView.defaultRenameExclusive
            : { _, _, _, _ in ENOTSUP }

        let existing = base.appendingPathComponent("existing.png")
        let sentinel = Data("keep-me".utf8)
        try sentinel.write(to: existing)
        do {
            try ApplePlayerView.writeScreenshotPNG(
                cgImage: img,
                to: existing.path,
                createParent: false,
                linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
                renameExclusive: renameFn
            )
            Issue.record("expected EEXIST for existing regular file")
        } catch let error as NSError {
            #expect(error.domain == NSPOSIXErrorDomain)
            #expect(error.code == Int(EEXIST))
        }
        #expect(try Data(contentsOf: existing) == sentinel)

        let danglingTarget = base.appendingPathComponent("outside.png")
        let symlink = base.appendingPathComponent("link.png")
        try FileManager.default.createSymbolicLink(at: symlink, withDestinationURL: danglingTarget)
        do {
            try ApplePlayerView.writeScreenshotPNG(
                cgImage: img,
                to: symlink.path,
                createParent: false,
                linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
                renameExclusive: renameFn
            )
            Issue.record("expected EEXIST for dangling symlink")
        } catch let error as NSError {
            #expect(error.domain == NSPOSIXErrorDomain)
            #expect(error.code == Int(EEXIST))
        }
        #expect(!FileManager.default.fileExists(atPath: danglingTarget.path))
        let entries = try FileManager.default.contentsOfDirectory(atPath: base.path).sorted()
        #expect(entries == ["existing.png", "link.png"])
    }

    @Test func testDirectFallbackFailureNeverUnlinksReplacementFileOrSymlink() throws {
        let img = try Self.makeTestCGImage(width: 16, height: 12)
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-shot-replace-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)

        // 1. Another process replaces the destination with a new regular file
        //    while we are copying, then our write fails: deferred cleanup must
        //    NOT unlink the replacement file (different inode).
        let replacedTarget = base.appendingPathComponent("replaced-file.png")
        let replacementBytes = Data("other-process-replacement".utf8)
        do {
            try ApplePlayerView.writeScreenshotPNG(
                cgImage: img,
                to: replacedTarget.path,
                createParent: false,
                linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
                renameExclusive: { _, _, _, _ in ENOTSUP },
                onBeforeDirectWrite: { destURL in
                    let otherTmp = base.appendingPathComponent("other-writer.tmp")
                    try replacementBytes.write(to: otherTmp)
                    try #require(Darwin.rename(otherTmp.path, destURL.path) == 0)
                    throw NSError(domain: NSPOSIXErrorDomain, code: Int(EIO))
                }
            )
            Issue.record("expected simulated write error")
        } catch let error as NSError {
            #expect(error.domain == NSPOSIXErrorDomain)
            #expect(error.code == Int(EIO))
        }
        #expect(try Data(contentsOf: replacedTarget) == replacementBytes)

        // 2. Another process replaces the destination with a symlink while we
        //    are copying, then cancellation hits: deferred cleanup must NOT
        //    unlink the replacement symlink.
        let replacedLink = base.appendingPathComponent("replaced-link.png")
        let linkDest = base.appendingPathComponent("real-target.png")
        do {
            try ApplePlayerView.writeScreenshotPNG(
                cgImage: img,
                to: replacedLink.path,
                createParent: false,
                linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
                renameExclusive: { _, _, _, _ in ENOTSUP },
                onBeforeDirectWrite: { destURL in
                    try #require(Darwin.unlink(destURL.path) == 0)
                    try FileManager.default.createSymbolicLink(at: destURL, withDestinationURL: linkDest)
                    throw CancellationError()
                }
            )
            Issue.record("expected CancellationError")
        } catch is CancellationError {
            // Expected.
        }
        var linkStat = stat()
        #expect(Darwin.lstat(replacedLink.path, &linkStat) == 0)
        #expect((linkStat.st_mode & S_IFMT) == S_IFLNK)

        // 3. Direct fallback never unlinks `destURL` by path on write failure
        //    (avoiding any lstat+unlink TOCTOU window in shared directories),
        //    while cleaning up all private staging directories.
        let ownPartial = base.appendingPathComponent("own-partial.png")
        do {
            try ApplePlayerView.writeScreenshotPNG(
                cgImage: img,
                to: ownPartial.path,
                createParent: false,
                linkItem: { _, _ in throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOTSUP)) },
                renameExclusive: { _, _, _, _ in ENOTSUP },
                onBeforeDirectWrite: { _ in
                    throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENOSPC))
                }
            )
            Issue.record("expected simulated ENOSPC")
        } catch let error as NSError {
            #expect(error.domain == NSPOSIXErrorDomain)
            #expect(error.code == Int(ENOSPC))
        }
        var partialStat = stat()
        #expect(Darwin.lstat(ownPartial.path, &partialStat) == 0)
        let entries = try FileManager.default.contentsOfDirectory(atPath: base.path)
        #expect(entries.allSatisfy { !$0.hasPrefix(".kankan-") })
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
