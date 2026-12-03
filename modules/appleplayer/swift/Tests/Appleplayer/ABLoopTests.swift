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
            loopFile: false, abLoopA: -1, abLoopB: -1
        ))
        return try #require(view.playerLayer)
    }
}
