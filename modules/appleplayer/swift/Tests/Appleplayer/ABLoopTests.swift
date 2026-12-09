import Foundation
import Testing
@testable import Appleplayer
import KSPlayer

@MainActor
@Suite(.mediaFixture)
struct ABLoopTests {
    @Test func setABLoopArmsValidRangesAndClearsInvalidRanges() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let layer = try openLayer(in: view)

        view.setABLoop(aSec: 0, bSec: 20.5)
        #expect(view.abLoopA == 0)
        #expect(view.abLoopB == 20.5)
        #expect(view.abLoopTimer == nil)
        view.player(layer: layer, state: .bufferFinished)
        let initialTimer = try #require(view.abLoopTimer)
        #expect(initialTimer.isValid)

        view.setABLoop(aSec: 5, bSec: 25)
        #expect(view.abLoopA == 5)
        #expect(view.abLoopB == 25)
        #expect(view.abLoopTimer === initialTimer)

        let invalid: [(Double, Double)] = [
            (10, 10), (10, 5), (-1, 20), (10, -1),
            (.nan, 20), (10, .nan), (-.infinity, 20), (10, .infinity),
        ]
        for (a, b) in invalid {
            view.setABLoop(aSec: 5, bSec: 25)
            let timer = try #require(view.abLoopTimer)
            view.setABLoop(aSec: a, bSec: b)
            #expect(view.abLoopA == -1)
            #expect(view.abLoopB == -1)
            #expect(view.abLoopTimer == nil)
            #expect(!timer.isValid)
        }
    }

    @Test func pauseInvalidatesTimerAndPlayingArmsItAgain() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let layer = try openLayer(in: view)
        let timer = try armLoop(in: view, layer: layer)

        view.pause()
        #expect(view.abLoopTimer == nil)
        #expect(!timer.isValid)
        #expect(view.abLoopA == 12.25)
        #expect(view.abLoopB == 20)

        view.player(layer: layer, state: .bufferFinished)
        let resumed = try #require(view.abLoopTimer)
        #expect(resumed.isValid)
        #expect(resumed !== timer)
    }

    @Test func finishInvalidatesTimer() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let layer = try openLayer(in: view)
        let timer = try armLoop(in: view, layer: layer)

        view.player(layer: layer, finish: nil)
        #expect(view.abLoopTimer == nil)
        #expect(!timer.isValid)
    }

    @Test func stopInvalidatesTimerAndResetsRange() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let layer = try openLayer(in: view)
        let timer = try armLoop(in: view, layer: layer)

        view.stop()
        #expect(view.abLoopTimer == nil)
        #expect(!timer.isValid)
        #expect(view.abLoopA == -1)
        #expect(view.abLoopB == -1)
    }

    @Test func stepSeeksAtOrPastBAndThrottlesRepeatedSeeks() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let layer = try openLayer(in: view)
        _ = try armLoop(in: view, layer: layer)

        var seeks: [Double] = []
        let seekTo: (Double) -> Void = { seeks.append($0) }
        for position in [19.999, .nan, .infinity] {
            view.stepABLoop(position: position, now: 10, seekTo: seekTo)
        }
        #expect(seeks.isEmpty)
        view.stepABLoop(position: 20, now: 10, seekTo: seekTo)
        #expect(seeks == [12.25])

        view.stepABLoop(position: 20.5, now: 10.25, seekTo: seekTo)
        #expect(seeks == [12.25])
        view.stepABLoop(position: 20.5, now: 10.31, seekTo: seekTo)
        #expect(seeks == [12.25, 12.25])

        view.pause()
        view.stepABLoop(position: 20.5, now: 11, seekTo: seekTo)
        #expect(seeks == [12.25, 12.25])
    }

    @Test func stepAllowsOnlyOneInFlightRewindAndThrottlesAfterSettlement() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let layer = try openLayer(in: view)
        _ = try armLoop(in: view, layer: layer)

        var clock: TimeInterval = 10.0
        var seeks: [Double] = []
        var completions: [(Bool) -> Void] = []
        let asyncSeek: (Double, @escaping (Bool) -> Void) -> Void = { target, completion in
            seeks.append(target)
            completions.append(completion)
        }

        // First rewind starts at B and stays open past 300ms while the demuxer
        // still reports the old playhead at B.
        view.stepABLoop(position: 20.0, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25])
        for tick in [10.05, 10.35, 10.70, 11.50] {
            clock = tick
            view.stepABLoop(position: 20.1, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        }
        #expect(seeks == [12.25], "An in-flight A-B rewind must never be superseded after 300 ms")

        // A slow failing seek (takes 1.5s > 300ms) must start its 300ms retry
        // cooldown at SETTLEMENT (11.50), not at submission (10.0).
        clock = 11.50
        completions.removeFirst()(false)
        clock = 11.55
        view.stepABLoop(position: 20.0, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25], "Must not retry immediately on the next tick after a slow seek failure")
        clock = 11.79
        view.stepABLoop(position: 20.0, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25], "Must respect full 300ms post-settlement cooldown")
        clock = 11.81
        view.stepABLoop(position: 20.0, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25, 12.25])

        // Releasing the retry resumes cleanly; reaching B again after cooldown starts the next cycle.
        clock = 11.85
        completions.removeFirst()(true)
        clock = 11.90
        view.stepABLoop(position: 12.5, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25, 12.25])
        clock = 12.20
        view.stepABLoop(position: 20.0, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25, 12.25, 12.25])
    }

    @Test func rangeEditAndManualSeekWaitForBackendSettlementAndSourceChangeResetsBarrier() async throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let layer = try openLayer(in: view)
        _ = try armLoop(in: view, layer: layer)

        var clock: TimeInterval = 10.0
        var seeks: [Double] = []
        var completions: [(Bool) -> Void] = []
        let asyncSeek: (Double, @escaping (Bool) -> Void) -> Void = { target, completion in
            seeks.append(target)
            completions.append(completion)
        }

        // Start an A-B rewind, then edit the range while the backend seek is still in flight.
        view.stepABLoop(position: 20.0, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25])
        let inFlightCompletion = completions.removeFirst()

        view.setABLoop(aSec: 2.0, bSec: 8.0)
        clock = 10.05
        view.stepABLoop(position: 8.5, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        clock = 10.50
        view.stepABLoop(position: 8.5, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25], "Editing A-B range must not bypass an in-flight backend seek")

        // Once the in-flight seek settles, the new range can trigger after the cooldown.
        clock = 10.55
        inFlightCompletion(true)
        clock = 10.90
        view.stepABLoop(position: 8.5, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25, 2.0])
        clock = 10.95
        completions.removeFirst()(true)

        // Manual seek holds the backend seek barrier until its async completion
        // settles on main, so the A-B timer cannot supersede it while in flight.
        view.seek(posSec: 3.0)
        clock = 11.50
        view.stepABLoop(position: 8.5, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25, 2.0], "A-B timer must not supersede an in-flight manual seek")

        // Let the cold manual seek's completion settle on the main queue.
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        clock = 11.60
        view.stepABLoop(position: 8.5, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25, 2.0, 2.0])
        let oldSourceCompletion = completions.removeFirst()

        // Replacing the source resets the barrier cleanly, and a stale completion
        // from the old source must not decrement or affect the new source's barrier.
        let nextLayer = try openLayer(in: view)
        _ = try armLoop(in: view, layer: nextLayer)
        clock = 12.0
        view.stepABLoop(position: 20.0, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25, 2.0, 2.0, 12.25])
        oldSourceCompletion(false)
        clock = 12.5
        view.stepABLoop(position: 20.0, now: clock, settledAt: { clock }, seekTo: asyncSeek)
        #expect(seeks == [12.25, 2.0, 2.0, 12.25], "Stale completion from old source must not clear the new source's barrier")
    }

    private func armLoop(in view: ApplePlayerView, layer: KSPlayerLayer) throws -> Timer {
        view.player(layer: layer, state: .bufferFinished)
        view.setABLoop(aSec: 12.25, bSec: 20)
        let timer = try #require(view.abLoopTimer)
        #expect(timer.isValid)
        return timer
    }

    private func openLayer(in view: ApplePlayerView) throws -> KSPlayerLayer {
        // With autoplay off, the layer remains initialized without reading media.
        try view.open(req: OpenRequest(
            url: "/unused.mp4", engine: "avplayer", userAgent: "", referer: "", preferredDPI: "",
            timeoutSec: 0, forceAVSync: false, hardwareDecode: false, secondOpen: false,
            miniBufferSec: 0.8, autoDeinterlace: false, deinterlaceDoubleRate: false,
            rtspOverTCP: false, audioDelayMs: 0, qualityEnhance: false, frameInterp: false,
            aspectMode: 0, autoPlay: false, volume: 1, muted: false, rate: 1,
            videoRotateDeg: 0, videoFlipH: false, videoFlipV: false, videoZoom: 1,
            videoBrightness: 0, videoContrast: 0, videoSaturation: 0,
            loopFile: false, abLoopA: -1, abLoopB: -1, liveStream: false, lowMemoryProfile: false
        ))
        return try #require(view.playerLayer)
    }
}
