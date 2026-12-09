import Foundation
import Testing
@testable import Appleplayer

@MainActor
@Suite(.mediaFixture)
struct OpenRequestSafetyTests {
    @Test func invalidMediaURLsFailWithoutEchoingInputOrReplacingPlayback() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        try view.open(req: request(url: "/unused.mp4"))
        let current = try #require(view.playerLayer)
        let credentials = "test-user" + ":" + "fake-value"
        for url in [
            "  ", "https://\(credentials)@[invalid?token=example-token",
            "file://\(credentials)@media.example/share/clip.mp4?token=example-token",
            "file://media-server/share/clip.mp4", "file://127.0.0.1/share/clip.mp4",
            "file://[::1]/share/clip.mp4", "data:text/plain,example", "concat:clip.mp4",
            "pipe:0", "subfile:clip.mp4", "ftp://media.example/clip.mp4",
        ] {
            do {
                try view.open(req: request(url: url))
                Issue.record("An invalid media URL was accepted")
            } catch {
                #expect(error.localizedDescription == "invalid media URL")
            }
            #expect(view.playerLayer === current)
        }
    }

    @Test func supportedMediaURLsReachTheEngine() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        for scheme in ["http", "https", "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp", "srt", "mms", "mmsh", "mmst"] {
            try view.open(req: request(url: "\(scheme)://media.example/clip"))
            #expect(view.playerLayer?.url.scheme == scheme)
        }
        for path in ["/unused clip.mp4", "file:///unused%20clip.mp4", "file://localhost/unused%20clip.mp4"] {
            try view.open(req: request(url: path))
            #expect(view.playerLayer?.url.isFileURL == true)
            #expect(view.playerLayer?.url.path == "/unused clip.mp4")
        }
    }

    @Test func openAndSetRateApplyTheSameBounds() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        for (input, expected): (Double, Float) in [
            (.nan, 1), (.infinity, 1), (-.infinity, 1), (0, 1), (-1, 1),
            (.leastNonzeroMagnitude, 0.25), (.greatestFiniteMagnitude, 4), (1.5, 1.5),
        ] {
            try view.open(req: request(url: "/unused.mp4", rate: input))
            #expect(view.playerLayer?.player.playbackRate == expected)
            #expect(view.playerLayer?.options.startPlayRate == expected)

            view.setRate(r: 2)
            view.setRate(r: input)
            #expect(view.playerLayer?.player.playbackRate == expected)
        }
    }

    @Test func openAndSetVolumeApplyTheSameBounds() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        for (input, expected): (Double, Float) in [
            (.nan, 1), (.infinity, 1), (-.infinity, 1), (0, 0), (-1, 0),
            (.greatestFiniteMagnitude, 1), (0.375, 0.375),
        ] {
            try view.open(req: request(url: "/unused.mp4", volume: input))
            #expect(view.playerLayer?.player.playbackVolume == expected)

            view.setVolume(v: 0.5)
            view.setVolume(v: input)
            #expect(view.playerLayer?.player.playbackVolume == expected)
        }
    }

    private func request(url: String, rate: Double = 1, volume: Double = 1) -> OpenRequest {
        OpenRequest(url: url, engine: "avplayer", userAgent: "", referer: "", preferredDPI: "",
                    timeoutSec: 0, forceAVSync: false, hardwareDecode: false, secondOpen: false,
                    miniBufferSec: 0.8, autoDeinterlace: false, deinterlaceDoubleRate: false,
                    rtspOverTCP: false, audioDelayMs: 0, qualityEnhance: false, frameInterp: false,
                    aspectMode: 0, autoPlay: false, volume: volume, muted: false, rate: rate,
                    videoRotateDeg: 0, videoFlipH: false, videoFlipV: false, videoZoom: 1,
                    videoBrightness: 0, videoContrast: 0, videoSaturation: 0,
                    loopFile: false, abLoopA: -1, abLoopB: -1, liveStream: false, lowMemoryProfile: false)
    }
}
