import AppKit
import os
import Testing
@testable import Appleplayer
@testable import KSPlayer

@MainActor
@Suite(.mediaFixture)
struct SwiftMEPlayerEmbeddedSubtitleTests {
    @Test func settledSnapshotsDeduplicateAndParkPollingUntilPlaybackWork() async throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let updates = OSAllocatedUnfairLock(initialState: [PlayerSnapshot]())
        let listener = view.onUpdate { snapshot in updates.withLock { $0.append(snapshot) } }
        defer { try? listener.close() }

        try view.open(req: request(engine: "ksplayer"))
        let layer = try #require(view.playerLayer)
        #expect(updates.withLock { $0.map(\.state) } == ["loading"])
        #expect(!view.isPolling)

        // Drive delegate events against the cold layer so playback time and
        // telemetry stay fixed while testing duplicate delivery.
        view.player(layer: layer, state: .readyToPlay)
        view.player(layer: layer, state: .readyToPlay)
        #expect(updates.withLock { $0.map(\.state) } == ["loading", "ready"])
        #expect(!view.isPolling)

        view.seek(posSec: 1)
        #expect(view.isPolling)
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(!view.isPolling)

        view.player(layer: layer, state: .bufferFinished)
        #expect(view.isPolling)
        view.player(layer: layer, bufferedCount: 1, consumeTime: 0)
        #expect(updates.withLock { $0.filter { $0.state == "playing" }.count } == 2)

        view.pause()
        view.pause()
        #expect(!view.isPolling)
        #expect(updates.withLock { $0.filter { $0.state == "paused" }.count } == 1)
        layer.bufferingProgress = 30
        view.player(layer: layer, bufferedCount: 2, consumeTime: 0)
        #expect(updates.withLock { $0.last?.bufferingProgress } == 30)

        view.player(layer: layer, state: .playedToTheEnd)
        view.player(layer: layer, finish: nil)
        #expect(!view.isPolling)
        #expect(updates.withLock { $0.filter { $0.state == "ended" }.count } == 1)
        let error = NSError(domain: "Test", code: 1)
        view.player(layer: layer, finish: error)
        view.player(layer: layer, finish: error)
        #expect(!view.isPolling)
        #expect(updates.withLock { $0.filter { $0.state == "failed" }.count } == 1)

        view.play()
        #expect(view.isPolling)
        try view.open(req: request(engine: "ksplayer"))
        let reopened = try #require(view.playerLayer)
        #expect(updates.withLock { $0.last?.state } == "loading")
        #expect(!view.isPolling)
        reopened.prepareToPlay()
        try await waitFor("cold open to reach ready") { view.snapshot().state == "ready" }
        #expect(!view.isPolling)
    }

    @Test func snapshotRemainsPausedUntilOrdinarySeekSettles() async throws {
        let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        defer { try? view.close() }
        try view.open(req: request(engine: "ksplayer"))
        let layer = try #require(view.playerLayer)
        layer.prepareToPlay()
        try await waitFor("buffered engine") { layer.player.seekable && layer.player.loadState == .playable }
        view.pause()

        view.seek(posSec: 1.2)
        try #require(layer.player.playbackState == .seeking)
        view.play()
        #expect(layer.player.playbackState == .seeking)
        #expect(view.snapshot().state == "paused")

        try await waitFor("playing snapshot after seek") { view.snapshot().state == "playing" }
        #expect(layer.player.isPlaying)
    }

    @Test func snapshotRemainsPausedUntilEOFRewindCompletes() async throws {
        let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        defer { try? view.close() }
        try view.open(req: request(engine: "ksplayer"))
        let layer = try #require(view.playerLayer)
        layer.prepareToPlay()
        try await waitFor("seekable engine") { layer.player.isReadyToPlay && layer.player.seekable }
        layer.finish(player: layer.player, error: nil)
        view.pause()

        view.play()
        #expect(layer.player.playbackState == .seeking)
        #expect(layer.state == .paused)
        #expect(view.snapshot().state == "paused")

        try await waitFor("playing snapshot after rewind") { view.snapshot().state == "playing" }
        #expect(layer.state == .bufferFinished)
        #expect(layer.player.isPlaying)
    }

    @Test func selectedEmbeddedTextFollowsPlaybackAndSeeks() async throws {
        let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        defer { try? view.close() }
        try view.open(req: request(engine: "ksplayer"))
        let layer = try #require(view.playerLayer)
        layer.prepareToPlay()
        try await waitFor("MEPlayer to prepare") { layer.player.isReadyToPlay }
        let overlay = try #require(view.subviews.compactMap { $0 as? EmbeddedSubtitleView }.first)
        let label = try #require(overlay.subviews.compactMap { $0 as? NSTextField }.first)
        let track = try #require(layer.player.tracks(mediaType: .subtitle).first)
        #expect(overlay.isHidden)
        #expect(overlay.hitTest(.zero) == nil)
        view.setFrameSize(NSSize(width: 800, height: 450))
        view.layoutSubtreeIfNeeded()
        #expect(overlay.frame == view.bounds)
        view.selectSubtitleTrack(trackID: Int(track.trackID))
        view.play()
        try await waitFor("embedded MOV_TEXT cue") { !overlay.isHidden && label.stringValue == "Loop test" }
        view.layoutSubtreeIfNeeded()
        #expect(label.frame.width > 0 && label.frame.height > 0 && overlay.bounds.contains(label.frame))
        try await waitFor("cue to expire") { layer.player.currentPlaybackTime > 0.9 && overlay.isHidden }
        #expect(label.stringValue.isEmpty)

        // The checked-in clip has a cue from 0.1 to 0.9s followed by a gap.
        view.seek(posSec: 0)
        view.play()
        try await waitFor("cue after rewind") { !overlay.isHidden && label.stringValue == "Loop test" }
        view.seek(posSec: 1.2)
        #expect(overlay.isHidden && label.stringValue.isEmpty)
        try await waitFor("seek into the gap") {
            layer.player.playbackState != .seeking && layer.player.currentPlaybackTime >= 1.2
        }
        #expect(overlay.isHidden && label.stringValue.isEmpty)

        view.seek(posSec: 0)
        view.play()
        try await waitFor("cue before deselection") { !overlay.isHidden }
        view.selectSubtitleTrack(trackID: -1)
        #expect(overlay.isHidden && label.stringValue.isEmpty)
        view.player(layer: layer, currentTime: 0.5, totalTime: 2)
        #expect(overlay.isHidden)
    }

    @Test func bitmapClearsOnDeselectEngineReplacementAndClose() async throws {
        let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        defer { try? view.close() }
        try view.open(req: request(engine: "ksplayer"))
        let layer = try #require(view.playerLayer)
        layer.prepareToPlay()
        try await waitFor("MEPlayer to prepare") { layer.player.isReadyToPlay }
        let overlay = try #require(view.subviews.compactMap { $0 as? EmbeddedSubtitleView }.first)
        let imageView = try #require(overlay.subviews.compactMap { $0 as? NSImageView }.first)
        let part = SubtitlePart(1.2, 1.8, attributedString: nil)
        let cg = try #require(CGContext(data: nil, width: 24, height: 8, bitsPerComponent: 8,
                                        bytesPerRow: 0, space: CGColorSpaceCreateDeviceRGB(),
                                        bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
        cg.setFillColor(NSColor.white.cgColor)
        cg.fill(CGRect(x: 0, y: 0, width: 24, height: 8))
        part.image = NSImage(cgImage: try #require(cg.makeImage()), size: .zero)
        func showBitmap(on layer: KSPlayerLayer) async throws {
            try await waitFor("MEPlayer to prepare") { layer.player.isReadyToPlay }
            let track = try #require(layer.player.tracks(mediaType: .subtitle).first as? FFmpegAssetTrack)
            view.selectSubtitleTrack(trackID: Int(track.trackID))
            try await waitFor("subtitle selection seek") { layer.player.playbackState != .seeking }
            let decoder = try #require(track.subtitle)
            decoder.outputRenderQueue.push(SubtitleFrame(part: part, timebase: track.timebase))
            view.player(layer: layer, currentTime: 1.3, totalTime: 2)
            // Embedded searches consume their result. Keep the image until its end.
            view.player(layer: layer, currentTime: 1.5, totalTime: 2)
            #expect(!overlay.isHidden && imageView.image === part.image)
        }
        try await showBitmap(on: layer)
        view.player(layer: layer, currentTime: 1.9, totalTime: 2)
        #expect(overlay.isHidden && imageView.image == nil)
        try await showBitmap(on: layer)
        view.selectSubtitleTrack(trackID: -1)
        #expect(overlay.isHidden && imageView.image == nil)
        try await showBitmap(on: layer)
        layer.player = KSAVPlayer(url: layer.url, options: layer.options)
        view.player(layer: layer, state: .preparing)
        #expect(overlay.superview == nil && overlay.isHidden && imageView.image == nil)

        try view.open(req: request(engine: "ksplayer"))
        let newLayer = try #require(view.playerLayer)
        newLayer.prepareToPlay()
        try await showBitmap(on: newLayer)
        try view.close()
        #expect(overlay.superview == nil && overlay.isHidden && imageView.image == nil)
    }

    @Test func droppingPlayerWithoutCloseReleasesOwnerAndClearsCaption() async throws {
        weak var owner: ApplePlayerView?
        let overlay: EmbeddedSubtitleView
        do {
            let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
            owner = view
            try view.open(req: request(engine: "ksplayer"))
            let layer = try #require(view.playerLayer)
            layer.prepareToPlay()
            try await waitFor("MEPlayer to prepare") { layer.player.isReadyToPlay }
            overlay = try #require(view.subviews.compactMap { $0 as? EmbeddedSubtitleView }.first)
            let track = try #require(layer.player.tracks(mediaType: .subtitle).first)
            view.selectSubtitleTrack(trackID: Int(track.trackID))
            view.play()
            try await waitFor("visible caption before releasing owner") { !overlay.isHidden }
            withExtendedLifetime(view) {}
        }
        try await waitFor("player deinit") { owner == nil }
        #expect(overlay.isHidden && overlay.superview == nil)
    }

    @Test func pictureInPictureMovesVisibleEmbeddedSubtitleWithRenderer() async throws {
        _ = NSApplication.shared
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 640, height: 360),
                              styleMask: [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        let inlineBounds = try #require(window.contentView).bounds
        let view = ApplePlayerView(frame: inlineBounds)
        window.contentView = view
        defer {
            try? view.close()
            window.close()
        }
        try view.open(req: request(engine: "ksplayer"))
        let layer = try #require(view.playerLayer)
        let player = try #require(layer.player as? KSMEPlayer)
        let renderer = try #require(player.videoOutput)
        layer.prepareToPlay()
        try await waitFor("PiP to become available") { view.snapshot().piPSupported }
        let overlay = try #require(view.subviews.compactMap { $0 as? EmbeddedSubtitleView }.first)
        let label = try #require(overlay.subviews.compactMap { $0 as? NSTextField }.first)
        let track = try #require(player.tracks(mediaType: .subtitle).first as? FFmpegAssetTrack)
        let decoder = try #require(track.subtitle)
        view.selectSubtitleTrack(trackID: Int(track.trackID))
        try await waitFor("subtitle selection seek") { player.playbackState != .seeking }
        let cue = SubtitlePart(1.2, 1.8, attributedString: NSAttributedString(string: "PiP caption"))
        decoder.outputRenderQueue.push(SubtitleFrame(part: cue, timebase: track.timebase))
        view.player(layer: layer, currentTime: 1.3, totalTime: 2)
        try #require(!overlay.isHidden && label.stringValue == "PiP caption")

        try view.togglePictureInPicture()
        let panel = try #require(renderer.window as? PictureInPicturePanel)
        let content = try #require(panel.contentView)
        #expect(overlay.superview === content)
        let videoIndex = try #require(content.subviews.firstIndex { $0 === renderer })
        let subtitleIndex = try #require(content.subviews.firstIndex { $0 === overlay })
        #expect(videoIndex < subtitleIndex)
        #expect(!overlay.isHidden && label.stringValue == "PiP caption")

        panel.setContentSize(NSSize(width: 320, height: 180))
        view.setFrameSize(NSSize(width: 800, height: 450))
        view.layoutSubtreeIfNeeded()
        content.layoutSubtreeIfNeeded()
        #expect(overlay.frame == content.bounds)

        panel.close()
        #expect(overlay.superview === view)
        let videoHost = try #require(renderer.superview)
        let inlineVideoIndex = try #require(view.subviews.firstIndex { $0 === videoHost })
        let inlineSubtitleIndex = try #require(view.subviews.firstIndex { $0 === overlay })
        #expect(inlineVideoIndex < inlineSubtitleIndex)
        #expect(overlay.frame == videoHost.frame)
    }

    private func request(engine: String) -> OpenRequest {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/loop-subtitles.mp4")
        return OpenRequest(url: url.path, engine: engine, userAgent: "", referer: "", preferredDPI: "",
                           timeoutSec: 0, forceAVSync: false, hardwareDecode: false, secondOpen: false,
                           miniBufferSec: 0.2, autoDeinterlace: false, deinterlaceDoubleRate: false,
                           rtspOverTCP: false, audioDelayMs: 0, qualityEnhance: false, frameInterp: false,
                           aspectMode: 0, autoPlay: false, volume: 0, muted: true, rate: 0.5,
                           videoRotateDeg: 0, videoFlipH: false, videoFlipV: false, videoZoom: 1,
                           videoBrightness: 0, videoContrast: 0, videoSaturation: 0,
                           loopFile: false, abLoopA: -1, abLoopB: -1)
    }

    private func waitFor(_ description: String, until condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while !condition() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
            try await Task.sleep(for: .milliseconds(10))
        }
    }
}
