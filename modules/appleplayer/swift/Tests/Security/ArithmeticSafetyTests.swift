import AVFAudio
import Foundation
import Libavutil
import Testing
@testable import KSPlayer

/// Covers the Wave5-Fix-04 arithmetic hardening: the seek/bitrate/thumbnail
/// paths build `Int64` values from packet timestamps, container-declared bit
/// rates and stream durations, and every one of those used to trap on a corrupt
/// stream. A trap kills the whole app, so the helpers and the boundaries they
/// guard are tested directly.
struct ArithmeticSafetyTests {
    @Test func frameCountsAndClockSyncHandleInvalidAndExtremeFrameRates() {
        let options = KSOptions()
        let clock = KSClock()
        let nextFrame = clock.getTime() + 1
        let fallback = options.videoClockSync(main: clock, nextVideoTime: nextFrame, fps: 24, frameCount: 2).1
        #expect(fallback == .remain)
        func adaptation(at fps: Float, loadedCount: Int, isPlayable: Bool) -> (Int64, Int64)? {
            let state = VideoAdaptationState(bitRates: [100, 200, 300], duration: 0, fps: fps,
                                             bitRateStates: [.init(bitRate: 200, time: -Double.greatestFiniteMagnitude)],
                                             isPlayable: isPlayable, loadedCount: loadedCount)
            return options.adaptable(state: state)
        }
        for fps: Float in [.nan, .infinity, -.infinity, 0, -1] {
            #expect(options.audioFrameMaxCount(fps: fps, channelCount: 2) == 2)
            #expect(adaptation(at: fps, loadedCount: 100, isPlayable: true) == nil)
            #expect(options.videoClockSync(main: clock, nextVideoTime: nextFrame, fps: Double(fps), frameCount: 2).1 == fallback)
        }
        #expect(options.audioFrameMaxCount(fps: 48, channelCount: 0) == 2)
        #expect(options.audioFrameMaxCount(fps: 48, channelCount: -1) == 2)
        #expect(options.audioFrameMaxCount(fps: .leastNonzeroMagnitude, channelCount: 1) == 2)
        #expect(options.audioFrameMaxCount(fps: 48.5, channelCount: 2) == 24)
        #expect(options.audioFrameMaxCount(fps: .greatestFiniteMagnitude, channelCount: .max) == .max)
        #expect(adaptation(at: .greatestFiniteMagnitude, loadedCount: .max, isPlayable: false)?.1 == 100)
        #expect(adaptation(at: .leastNonzeroMagnitude, loadedCount: 1, isPlayable: true)?.1 == 300)
        #expect(options.videoClockSync(main: clock, nextVideoTime: nextFrame, fps: .greatestFiniteMagnitude, frameCount: 2).1 == .remain)
        #expect(options.videoClockSync(main: clock, nextVideoTime: nextFrame, fps: .leastNonzeroMagnitude, frameCount: 2).1 == .next)
    }

    // MARK: - safeSeconds

    @Test func safeSecondsZeroesNonFinite() {
        #expect(safeSeconds(.nan) == 0)
        #expect(safeSeconds(.signalingNaN) == 0)
        #expect(safeSeconds(.infinity) == 0)
        #expect(safeSeconds(-.infinity) == 0)
    }

    @Test func safeSecondsPassesFiniteValuesThrough() {
        #expect(safeSeconds(0) == 0)
        #expect(safeSeconds(-12.5) == -12.5)
        #expect(safeSeconds(1_000_000) == 1_000_000)
    }

    // MARK: - clampToInt64

    @Test func clampToInt64RejectsNonFinite() {
        #expect(clampToInt64(.nan) == 0)
        #expect(clampToInt64(.infinity) == 0)
        #expect(clampToInt64(-.infinity) == 0)
    }

    @Test func clampToInt64ClampsOutOfRange() {
        #expect(clampToInt64(1e300) == .max)
        #expect(clampToInt64(-1e300) == .min)
        // 2^63 exactly: `Int64(_:)` traps here.
        #expect(clampToInt64(Double(Int64.max)) == .max)
        #expect(clampToInt64(-Double(Int64.max)) == .min)
    }

    @Test func clampToInt64KeepsNormalValues() {
        #expect(clampToInt64(0) == 0)
        #expect(clampToInt64(90) == 90)
        #expect(clampToInt64(3_600.9) == 3_600)
        // Truncation toward zero, matching `Int64(Double)`.
        #expect(clampToInt64(-3.9) == -3)
    }

    // MARK: - multiplyClamped

    @Test func multiplyClampedDoesNotOverflow() {
        #expect(multiplyClamped(3, 4) == 12)
        #expect(multiplyClamped(0, .max) == 0)
        #expect(multiplyClamped(-3, 4) == -12)
        // The bit-rate scaling that used to trap: a byte offset of 2^62 times
        // a 180 000 bps fallback.
        #expect(multiplyClamped(Int64.max / 2, 180_000) == .max)
        #expect(multiplyClamped(Int64.min / 2, 180_000) == .min)
        #expect(multiplyClamped(Int64.max, Int64.max) == .max)
        #expect(multiplyClamped(Int64.min, Int64.max) == .min)
        // -1 * Int64.max is -Int64.max, which is representable: no clamp, and
        // importantly not Int64.min either.
        #expect(multiplyClamped(-1, Int64.max) == -Int64.max)
        #expect(multiplyClamped(-2, Int64.max) == .min)
    }

    // MARK: - addClamped

    @Test func addClampedDoesNotOverflow() {
        #expect(addClamped(1, 2) == 3)
        #expect(addClamped(0, .min) == .min)
        #expect(addClamped(.max, 1) == .max)
        #expect(addClamped(.max, .max) == .max)
        #expect(addClamped(.min, -1) == .min)
        #expect(addClamped(.min, .min) == .min)
        #expect(addClamped(.max, .min) == -1)
    }

    // MARK: - Seek target reconstruction

    @Test(arguments: [Double.nan, .infinity, -.infinity, 1e300, -.greatestFiniteMagnitude])
    func seekTargetSurvivesHostileTimestamps(_ hostile: Double) {
        for byBytes in [true, false] {
            let result = demuxSeekParameters(to: hostile, start: hostile, clock: 1, byteSeek: byBytes ? (1, 0) : nil)
            #expect(result.min <= result.target && result.target <= result.max)
        }
    }

    @Test func byteSeekFallsBackWhenBitRateIsZero() {
        // MPEG-TS declares bit_rate == 0. `if let bitRate = ...` used to match 0
        // and scale the offset to nothing, so every seek stayed at the start.
        let fallback = demuxSeekParameters(to: 1, start: 0, clock: 0, byteSeek: (1_000, 0))
        let declared = demuxSeekParameters(to: 1, start: 0, clock: 0, byteSeek: (1_000, 1_440_000))
        #expect(fallback.target == 181_000)
        #expect(declared.target == fallback.target)
    }

    @Test func seekTargetIsUnaffectedByNonFiniteState() {
        // A NaN time must behave exactly like a 0-second time, not poison the
        // comparison chain silently.
        let result = demuxSeekParameters(to: .nan, start: .nan, clock: .nan, byteSeek: nil)
        #expect(result.target == 0)
    }

    @Test func backwardSeekUsesRelativePositionAndPreservesFractionalSeconds() {
        let timestamp = demuxSeekParameters(to: 1.5, start: 10, clock: 13, byteSeek: nil)
        #expect(timestamp.target == 11_500_000)
        #expect(timestamp.max == 12_999_998)
        let byteOffset = demuxSeekParameters(to: 1.5, start: 10, clock: 13, byteSeek: (2_000_000, 8_000_000))
        #expect(byteOffset.target == 500_000)
        #expect(byteOffset.max == 1_999_998)
        let extreme = demuxSeekParameters(to: -.greatestFiniteMagnitude, start: 0, clock: 1, byteSeek: nil)
        #expect(extreme.target == Int64.min)
        #expect(extreme.target <= extreme.max)
    }

    // MARK: - Thumbnail geometry

    private func thumbnailHeight(thumbWidth: Int32, sourceWidth: Int32, sourceHeight: Int32) -> Int32? {
        ThumbnailController.scaledHeight(width: thumbWidth, sourceWidth: sourceWidth, sourceHeight: sourceHeight)
    }

    @Test func thumbnailHeightRejectsDegenerateGeometry() {
        #expect(thumbnailHeight(thumbWidth: 0, sourceWidth: 1920, sourceHeight: 1080) == nil)
        #expect(thumbnailHeight(thumbWidth: 240, sourceWidth: 0, sourceHeight: 1080) == nil)
        #expect(thumbnailHeight(thumbWidth: 240, sourceWidth: 1920, sourceHeight: 0) == nil)
    }

    @Test func thumbnailHeightScalesProportionally() {
        #expect(thumbnailHeight(thumbWidth: 240, sourceWidth: 1920, sourceHeight: 1080) == 135)
        #expect(thumbnailHeight(thumbWidth: 480, sourceWidth: 1920, sourceHeight: 1080) == 270)
        // A portrait source keeps the aspect ratio.
        #expect(thumbnailHeight(thumbWidth: 240, sourceWidth: 1080, sourceHeight: 1920) == 426)
    }

    @Test func thumbnailHeightNeverReachesZero() {
        // A wildly tall/short frame still produces a drawable height.
        #expect(thumbnailHeight(thumbWidth: 1, sourceWidth: 8192, sourceHeight: 1) == 1)
        #expect(thumbnailHeight(thumbWidth: 1, sourceWidth: 100_000, sourceHeight: 1) == 1)
    }

    @Test func thumbnailHeightRejectsUnrepresentableOutput() {
        #expect(thumbnailHeight(thumbWidth: .max, sourceWidth: 1, sourceHeight: .max) == nil)
    }

    @Test func audioRenderTimestampScalesExtremeDurationsBeforeClamping() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2))
        let frame = AudioFrame(dataSize: 0, audioFormat: format)
        #expect(frame.timestamp(afterReading: 0) == nil)
        frame.numberOfSamples = 8
        frame.duration = Int64.max
        #expect(frame.timestamp(afterReading: 4) == Int64.max / 2)
        #expect(frame.timestamp(afterReading: 9) == nil)
        frame.duration = Int64.min
        #expect(frame.timestamp(afterReading: 8) == Int64.min)
    }
}
