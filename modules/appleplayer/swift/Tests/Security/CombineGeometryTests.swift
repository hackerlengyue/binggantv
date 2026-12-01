import AppKit
import CoreAudioTypes
import CoreGraphics
import Foundation
import Libavutil
import Testing
@testable import KSPlayer

/// Covers the Wave5-Fix-04 memory and geometry guards: `CGImage.combine` sized
/// its context from container-supplied rectangles, `AVChannelLayout` was
/// struct-copied (which aliases the heap `u.map` of a CUSTOM layout), and
/// `layoutTag` read `u.mask` for orders that do not store a mask.
struct CombineGeometryTests {
    // MARK: - Helpers

    /// A tiny opaque RGBA image, used as a placement target.
    private func makeImage(width: Int, height: Int) -> CGImage? {
        let colorSpace = CGColorSpaceCreateDeviceRGB()
        guard let context = CGContext(data: nil, width: width, height: height, bitsPerComponent: 8,
                                     bytesPerRow: 0, space: colorSpace,
                                     bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
        else { return nil }
        context.setFillColor(CGColor(red: 1, green: 0, blue: 0, alpha: 1))
        context.fill(CGRect(x: 0, y: 0, width: width, height: height))
        return context.makeImage()
    }

    // MARK: - CGImage.combine

    @Test func combineRejectsEmptyAndReturnsSingleImage() throws {
        #expect(CGImage.combine(images: []) == nil)
        let image = try #require(makeImage(width: 4, height: 4))
        let single = CGImage.combine(images: [(CGRect(x: 0, y: 0, width: 4, height: 4), image)])
        // The single-image fast path hands the original back untouched.
        #expect(single === image)
    }

    @Test func combineUsesSaneStride() throws {
        let left = try #require(makeImage(width: 16, height: 16))
        let right = try #require(makeImage(width: 16, height: 16))
        let combined = try #require(CGImage.combine(images: [
            (CGRect(x: 0, y: 0, width: 16, height: 16), left),
            (CGRect(x: 16, y: 0, width: 16, height: 16), right),
        ]))
        #expect(combined.width == 32)
        #expect(combined.height == 16)
        // The old fixed stride of `4 * 8 * 8 * width` was 64x the framebuffer.
        // `bytesPerRow: 0` lets Core Graphics pick the minimum aligned stride.
        #expect(combined.bytesPerRow >= combined.width * 4)
        #expect(combined.bytesPerRow <= combined.width * 4 * 8)
    }

    @Test(arguments: [
        CGRect(x: 0, y: 0, width: CGFloat.infinity, height: 10),
        CGRect(x: 0, y: 0, width: 10, height: CGFloat.infinity),
        CGRect(x: CGFloat.nan, y: 0, width: 10, height: 10),
        CGRect(x: 0, y: CGFloat.nan, width: 10, height: 10),
        CGRect(x: 0, y: 0, width: CGFloat.nan, height: 10),
        CGRect(x: -CGFloat.infinity, y: 0, width: 10, height: 10),
    ])
    func combineRejectsNonFiniteRect(_ rect: CGRect) throws {
        let image = try #require(makeImage(width: 4, height: 4))
        // `Int(rect.maxX)` traps on these; combine must bail out instead.
        #expect(CGImage.combine(images: [(rect, image), (rect, image)]) == nil)
    }

    @Test(arguments: [
        CGRect(x: 0, y: 0, width: 0, height: 0),
        CGRect(x: 0, y: 0, width: -40, height: -40),
        CGRect(x: 0, y: 0, width: 100_000, height: 100),
        CGRect(x: 0, y: 0, width: 100, height: 100_000),
    ])
    func combineRejectsUnreasonableSizes(_ rect: CGRect) throws {
        let image = try #require(makeImage(width: 4, height: 4))
        // A 100k x 100 canvas at 4 bytes per pixel would be 40 MB here, and the
        // old stride multiplied that by 64.
        #expect(CGImage.combine(images: [(rect, image), (rect, image)]) == nil)
    }

    @Test func combineAcceptsBoundarySizes() throws {
        let image = try #require(makeImage(width: 4, height: 4))
        let combined = CGImage.combine(images: [
            (CGRect(x: 0, y: 0, width: CGFloat(CGImage.maxCombineDimension), height: 1), image),
            (CGRect(x: 0, y: 0, width: 1, height: 1), image),
        ])
        #expect(combined?.width == CGImage.maxCombineDimension)
    }

    // MARK: - AVChannelLayout.layoutTag

    @Test func layoutTagReturnsStereoForNativeMask() {
        let layout = AVChannelLayout.defaultValue
        #expect(layout.order == AV_CHANNEL_ORDER_NATIVE)
        // kAudioChannelLayoutTag_Stereo; layoutTag maps the stereo mask to it.
        #expect(layout.layoutTag == AudioChannelLayoutTag(kAudioChannelLayoutTag_Stereo))
    }

    /// A CUSTOM layout stores a heap pointer in `u`, so reading `u.mask` would
    /// interpret that pointer as a bitmask. It must simply have no tag.
    @Test func layoutTagRejectsCustomOrder() {
        // A valid CUSTOM layout needs a real map: FFmpeg walks it.
        let count = Int32(2)
        guard let rawMap = av_malloc(Int(count) * MemoryLayout<AVChannelCustom>.stride) else {
            return
        }
        let map = rawMap.bindMemory(to: AVChannelCustom.self, capacity: Int(count))
        for i in 0 ..< Int(count) {
            map.advanced(by: i).initialize(to: AVChannelCustom())
            map.advanced(by: i).pointee.id = AVChannel(rawValue: Int32(i) + 1)
        }
        var custom = AVChannelLayout(order: AV_CHANNEL_ORDER_CUSTOM, nb_channels: count,
                                    u: AVChannelLayout.__Unnamed_union_u(map: map), opaque: nil)
        defer { av_channel_layout_uninit(&custom) }
        // The mask happens to equal stereo's mask, so reading `u.mask` instead
        // of branching on `order` would wrongly report a stereo tag.
        #expect(custom.layoutTag == nil)
    }

    @Test func customLayoutWithoutMapIsSafeToDescribeCompareAndCopy() {
        var layout = AVChannelLayout(order: AV_CHANNEL_ORDER_CUSTOM, nb_channels: 2,
                                    u: AVChannelLayout.__Unnamed_union_u(map: nil), opaque: nil)
        defer { av_channel_layout_uninit(&layout) }
        #expect(!layout.description.isEmpty)
        #expect(layout.layoutTag == nil)
        #expect(layout != AVChannelLayout.defaultValue)
        var copy = layout.ownedCopy()
        defer { av_channel_layout_uninit(&copy) }
        #expect(copy.safeChannelCount == 0)
    }

    @Test func layoutTagRejectsUnspecOrder() {
        var layout = AVChannelLayout(order: AV_CHANNEL_ORDER_UNSPEC, nb_channels: 2,
                                    u: AVChannelLayout.__Unnamed_union_u(mask: 0), opaque: nil)
        defer { av_channel_layout_uninit(&layout) }
        #expect(layout.layoutTag == nil)
    }

    @Test func layoutTagRejectsNativeMaskWithoutTag() {
        // A native mask that is not in `layoutMapTuple` (e.g. only a low-
        // frequency channel) has no AudioChannelLayoutTag.
        var layout = AVChannelLayout(order: AV_CHANNEL_ORDER_NATIVE, nb_channels: 1,
                                    u: AVChannelLayout.__Unnamed_union_u(mask: 0x8), opaque: nil)
        defer { av_channel_layout_uninit(&layout) }
        #expect(layout.layoutTag == nil)
    }

    // MARK: - AVChannelLayout.ownedCopy

    @Test func ownedCopyDuplicatesNativeLayout() {
        var source = AVChannelLayout.defaultValue
        var copy = source.ownedCopy()
        defer {
            av_channel_layout_uninit(&copy)
            av_channel_layout_uninit(&source)
        }
        #expect(copy.nb_channels == source.nb_channels)
        #expect(copy.order == source.order)
        #expect(av_channel_layout_compare(&copy, &source) == 0)
        // Independent storage: freeing the source must not disturb the copy.
        av_channel_layout_uninit(&source)
        #expect(copy.nb_channels == 2)
    }

    @Test func ownedCopySurvivesSourceUninitForCustomLayout() throws {
        // Build a real CUSTOM layout, whose `u.map` lives on FFmpeg's heap.
        // The map MUST come from av_malloc: av_channel_layout_uninit releases it
        // with av_free, and Swift's allocator is not interchangeable.
        let count = Int32(6)
        let rawMap = try #require(av_malloc(Int(count) * MemoryLayout<AVChannelCustom>.stride))
        let map = rawMap.bindMemory(to: AVChannelCustom.self, capacity: Int(count))
        for i in 0 ..< Int(count) {
            map.advanced(by: i).initialize(to: AVChannelCustom())
            map.advanced(by: i).pointee.id = AVChannel(rawValue: Int32(i))
        }
        var custom = AVChannelLayout(order: AV_CHANNEL_ORDER_CUSTOM, nb_channels: count,
                                    u: AVChannelLayout.__Unnamed_union_u(map: map), opaque: nil)

        var copy = custom.ownedCopy()
        defer { av_channel_layout_uninit(&copy) }
        // The copy owns its own map: it must still describe the same layout
        // after the original (and its heap map) is gone.
        av_channel_layout_uninit(&custom)
        #expect(copy.order == AV_CHANNEL_ORDER_CUSTOM)
        #expect(copy.nb_channels == count)
        #expect(copy.u.map != nil)
        // Reading through the copy after the source was freed is the UAF the
        // struct-copy used to cause; this must not crash.
        #expect(copy.u.map?.pointee.id == AVChannel(rawValue: 0))
    }

    @Test func safeChannelCountNeverGoesNegative() {
        var layout = AVChannelLayout(order: AV_CHANNEL_ORDER_NATIVE, nb_channels: -3,
                                    u: AVChannelLayout.__Unnamed_union_u(mask: 0), opaque: nil)
        defer { av_channel_layout_uninit(&layout) }
        // `UInt32(-3)` / `AVAudioChannelCount(-3)` used to trap on this.
        #expect(layout.safeChannelCount == 0)
        #expect(AVChannelLayout.defaultValue.safeChannelCount == 2)
    }
}
