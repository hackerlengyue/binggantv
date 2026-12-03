import Foundation
import QuartzCore
import Testing
@testable import Appleplayer

/// The bridge converts engine-reported geometry and bitrates with
/// `safeRoundedInt` / `safeInt64` because a plain `Int(_:)` / `Int64(_:)`
/// traps (SIGTRAP) on NaN, infinity and out-of-range values. AVFoundation
/// does report both `Double.infinity` (an unrestricted `preferredPeakBitRate`
/// rendition, a stalled HLS segment counter) and `Double.nan` while a stream
/// opens, so these conversions are a crash boundary and are tested directly.
struct NonFiniteConversionTests {
    /// Values that trap a naive conversion. `Double(Int64.max)` is 2^63 — the
    /// rounding-up case that makes `Int64(Double(Int64.max))` trap.
    private static let trapBait: [Double] = [
        .infinity,
        -.infinity,
        .nan,
        .signalingNaN,
        .greatestFiniteMagnitude,
        -.greatestFiniteMagnitude,
        1e300,
        -1e300,
        2e19,
        -2e19,
        Double(Int64.max),
        -Double(Int64.max),
        Double(Int64.max).nextUp,
        Double(Int.max),
        Double(UInt64.max),
        9_223_372_036_854_774_784.0,
        -9_223_372_036_854_774_784.0,
    ]

    // MARK: - safeRoundedInt

    @Test func testSafeRoundedIntRejectsNonFinite() {
        #expect(safeRoundedInt(.infinity) == 0)
        #expect(safeRoundedInt(-.infinity) == 0)
        #expect(safeRoundedInt(.nan) == 0)
        #expect(safeRoundedInt(.signalingNaN) == 0)
        // An infinite dimension must never reach a snapshot as a bogus positive
        // size: 0 means "unknown" to Go.
        #expect(safeRoundedInt(.infinity) <= 0)
    }

    @Test func testSafeRoundedIntClampsOutOfRangeValues() {
        #expect(safeRoundedInt(1e300) == Int.max)
        #expect(safeRoundedInt(.greatestFiniteMagnitude) == Int.max)
        // This is 2^63: `Double(Int64.max)` itself. It is NOT representable as
        // Int, and `Int(Double(Int64.max))` traps.
        #expect(Double(Int64.max) == 9_223_372_036_854_775_808.0)
        #expect(safeRoundedInt(Double(Int64.max)) == Int.max)
        #expect(safeRoundedInt(Double(Int64.max).nextUp) == Int.max)
        #expect(safeRoundedInt(Double(UInt64.max)) == Int.max)

        #expect(safeRoundedInt(-1e300) == Int.min)
        #expect(safeRoundedInt(-.greatestFiniteMagnitude) == Int.min)
        #expect(safeRoundedInt(-Double(Int64.max)) == Int.min)
        #expect(safeRoundedInt(-Double(Int64.max)) <= 0)
    }

    @Test func testSafeRoundedIntRoundsNormalValues() {
        #expect(safeRoundedInt(0) == 0)
        #expect(safeRoundedInt(1920) == 1920)
        #expect(safeRoundedInt(1080.4) == 1080)
        #expect(safeRoundedInt(1080.5) == 1081)
        #expect(safeRoundedInt(1919.6) == 1920)
        // Sample rates arrive as Double from an AudioStreamBasicDescription.
        #expect(safeRoundedInt(44_100) == 44_100)
        #expect(safeRoundedInt(48_000.0) == 48_000)
        // Negative values keep their sign so the caller can clamp; rounding is
        // half-away-from-zero like `Double.rounded()`.
        #expect(safeRoundedInt(-0.4) == 0)
        #expect(safeRoundedInt(-3.6) == -4)
        #expect(safeRoundedInt(-1920) == -1920)
    }

    // MARK: - safeInt64

    @Test func testSafeInt64RejectsNonFinite() {
        #expect(safeInt64(.infinity) == 0)
        #expect(safeInt64(-.infinity) == 0)
        #expect(safeInt64(.nan) == 0)
        #expect(safeInt64(.signalingNaN) == 0)
    }

    @Test func testSafeInt64ClampsOutOfRangeValues() {
        #expect(safeInt64(1e300) == Int64.max)
        #expect(safeInt64(.greatestFiniteMagnitude) == Int64.max)
        // `Double(Int64.max)` rounds up to 2^63, so `Int64(_:)` traps even
        // though the source looks exactly like Int64.max.
        #expect(safeInt64(Double(Int64.max)) == Int64.max)
        #expect(safeInt64(Double(Int64.max).nextUp) == Int64.max)
        #expect(safeInt64(Double(Int64.max).nextDown) == 9_223_372_036_854_774_784)

        #expect(safeInt64(-1e300) == Int64.min)
        #expect(safeInt64(-.greatestFiniteMagnitude) == Int64.min)
        #expect(safeInt64(-Double(Int64.max)) == Int64.min)
    }

    @Test func testSafeInt64KeepsNormalBitrates() {
        #expect(safeInt64(0) == 0)
        // A 38 Mbps 4K live rendition, an 8 Mbps HEVC stream and an audio rate.
        #expect(safeInt64(38_000_000) == 38_000_000)
        #expect(safeInt64(8_000_000.75) == 8_000_000)
        #expect(safeInt64(192_000) == 192_000)
        // Truncation toward zero, matching `Int64(Double)`.
        #expect(safeInt64(-1.9) == -1)
        #expect(safeInt64(-8_000_000) == -8_000_000)
    }

    // MARK: - Crash boundary

    @Test func testNoTrapOnAnyHostileDouble() {
        // Include both unrepresentable values and their nearest valid neighbors.
        for value in Self.trapBait {
            let int = safeRoundedInt(value)
            let long = safeInt64(value)
            #expect(int >= Int.min && int <= Int.max)
            #expect(long >= Int64.min && long <= Int64.max)
        }
    }

    @Test func testExhaustiveSweepNearTheInt64Boundary() {
        // Every step below 2^63 fits exactly. At 2^63 and above, conversion
        // must saturate without attempting an overflowing cast.
        let boundary = -Double(Int64.min)
        #expect(safeInt64(boundary) == Int64.max)
        #expect(safeRoundedInt(boundary) == Int.max)
        var value = boundary
        for _ in 0 ..< 64 {
            value = value.nextDown
            #expect(safeInt64(value) == Int64(exactly: value))
            #expect(safeRoundedInt(value) == Int(exactly: value))
        }
        value = boundary
        for _ in 0 ..< 64 {
            value = value.nextUp
            #expect(safeInt64(value) == Int64.max)
            #expect(safeRoundedInt(value) == Int.max)
        }
    }
}

struct SnapshotCounterTests {
    @Test func countsIgnoreNegativesAndSaturate() {
        #expect(addTelemetryCount(Int64(9), -1) == 9)
        #expect(addTelemetryCount(Int64(9), 4) == 13)
        #expect(addTelemetryCount(Int64.max - 1, 2) == Int64.max)
        #expect(addTelemetryCount(Int.max, 1) == Int.max)
    }
}

struct PlayerPictureControlsTests {
    @Test func colorFilterValuesComposeWithEnhancement() {
        let neutral = videoColorFilterValues(brightness: 0, contrast: 0, saturation: 0, enhanced: false)
        #expect(neutral.brightness == 0)
        #expect(neutral.contrast == 1)
        #expect(neutral.saturation == 1)
        let adjusted = videoColorFilterValues(brightness: 50, contrast: -100, saturation: 100, enhanced: true)
        #expect(adjusted.brightness == 0.25)
        #expect(abs(adjusted.contrast - 0.265) < 0.0001)
        #expect(abs(adjusted.saturation - 2.1) < 0.0001)
    }

    @Test(arguments: [0, 90, 180, 270])
    func rotationAndFlipKeepTheVideoCenterFixed(degrees: Int) {
        let bounds = CGRect(x: 0, y: 0, width: 160, height: 90)
        let center = CGPoint(x: bounds.midX, y: bounds.midY)
        let transform = centeredVideoTransform(bounds: bounds, anchor: .zero, degrees: degrees, scaleX: -2, scaleY: 2)
        let affine = CATransform3DGetAffineTransform(transform)
        let transformed = center.applying(affine)
        #expect(abs(transformed.x - center.x) < 0.0001)
        #expect(abs(transformed.y - center.y) < 0.0001)
        #expect(CGPoint.zero.applying(affine) != .zero)
    }
}
