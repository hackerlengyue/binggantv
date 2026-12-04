import AppKit
import AVFoundation
import CoreImage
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
        let pipVideoHost = try #require(renderer.superview)
        let videoIndex = try #require(content.subviews.firstIndex { $0 === pipVideoHost })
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

    @Test func pictureInPicturePreservesPictureAdjustmentsAndKeepsSubtitlesUpright() async throws {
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
        let videoHost = try #require(renderer.superview)

        // Apply rotation, flip, zoom, sharpen, and color equalizer before entering PiP.
        view.setVideoTransform(rotateDeg: 90, flipH: true, flipV: false, zoom: 1.5)
        view.setVideoColor(brightness: 20, contrast: 30, saturation: -40)
        view.setQualityEnhance(enabled: true)
        view.layoutSubtreeIfNeeded()

        let inlineExpected = centeredVideoTransform(
            bounds: videoHost.bounds,
            anchor: try #require(videoHost.layer).anchorPoint,
            degrees: 90,
            scaleX: -1.5,
            scaleY: 1.5
        )
        #expect(CATransform3DEqualToTransform(try #require(videoHost.layer).transform, inlineExpected))
        #expect(videoHost.contentFilters.map(\.name) == ["CISharpenLuminance", "CIColorControls"])
        #expect(overlay.contentFilters.isEmpty)

        // Enter PiP: host container moves with transforms & color filters; subtitle overlay stays upright.
        try view.togglePictureInPicture()
        let panel = try #require(renderer.window as? PictureInPicturePanel)
        let content = try #require(panel.contentView)
        #expect(renderer.superview === videoHost)
        #expect(videoHost.superview === content)
        #expect(overlay.superview === content)
        #expect(content.layer?.masksToBounds == true)
        let pipEnteredExpected = centeredVideoTransform(
            bounds: videoHost.bounds,
            anchor: try #require(videoHost.layer).anchorPoint,
            degrees: 90,
            scaleX: -1.5,
            scaleY: 1.5
        )
        #expect(CATransform3DEqualToTransform(try #require(videoHost.layer).transform, pipEnteredExpected))
        #expect(videoHost.contentFilters.map(\.name) == ["CISharpenLuminance", "CIColorControls"])
        #expect(overlay.contentFilters.isEmpty)
        #expect(CATransform3DIsIdentity(overlay.layer?.transform ?? CATransform3DIdentity))

        // Resize PiP: 90-degree host frame stays swapped and centered; transform recomputes for new bounds.
        panel.setContentSize(NSSize(width: 240, height: 420))
        content.layoutSubtreeIfNeeded()
        #expect(abs(videoHost.frame.width - content.bounds.height) < 0.5)
        #expect(abs(videoHost.frame.height - content.bounds.width) < 0.5)
        #expect(abs(videoHost.frame.midX - content.bounds.midX) < 0.5)
        #expect(abs(videoHost.frame.midY - content.bounds.midY) < 0.5)
        let pipResizedExpected = centeredVideoTransform(
            bounds: videoHost.bounds,
            anchor: try #require(videoHost.layer).anchorPoint,
            degrees: 90,
            scaleX: -1.5,
            scaleY: 1.5
        )
        #expect(CATransform3DEqualToTransform(try #require(videoHost.layer).transform, pipResizedExpected))
        #expect(videoHost.contentFilters.map(\.name) == ["CISharpenLuminance", "CIColorControls"])

        // Live picture updates while in PiP.
        view.setVideoTransform(rotateDeg: 180, flipH: false, flipV: true, zoom: 2.0)
        view.setVideoColor(brightness: -10, contrast: 40, saturation: 25)
        view.setQualityEnhance(enabled: false)
        content.layoutSubtreeIfNeeded()
        #expect(videoHost.frame == content.bounds)
        let pipUpdatedExpected = centeredVideoTransform(
            bounds: videoHost.bounds,
            anchor: try #require(videoHost.layer).anchorPoint,
            degrees: 180,
            scaleX: 2.0,
            scaleY: -2.0
        )
        #expect(CATransform3DEqualToTransform(try #require(videoHost.layer).transform, pipUpdatedExpected))
        #expect(videoHost.contentFilters.map(\.name) == ["CIColorControls"])
        let colorFilter = try #require(videoHost.contentFilters.first)
        let expectedColor = videoColorFilterValues(brightness: -10, contrast: 40, saturation: 25, enhanced: false)
        #expect(abs(((colorFilter.value(forKey: kCIInputBrightnessKey) as? NSNumber)?.floatValue ?? 0) - expectedColor.brightness) < 0.001)
        #expect(abs(((colorFilter.value(forKey: kCIInputContrastKey) as? NSNumber)?.floatValue ?? 0) - expectedColor.contrast) < 0.001)
        #expect(abs(((colorFilter.value(forKey: kCIInputSaturationKey) as? NSNumber)?.floatValue ?? 0) - expectedColor.saturation) < 0.001)
        #expect(overlay.contentFilters.isEmpty)
        #expect(CATransform3DIsIdentity(overlay.layer?.transform ?? CATransform3DIdentity))

        // Return inline: transforms & color filters stay intact with no double-application.
        panel.close()
        view.layoutSubtreeIfNeeded()
        #expect(videoHost.superview === view)
        #expect(renderer.superview === videoHost)
        #expect(overlay.superview === view)
        let restoredExpected = centeredVideoTransform(
            bounds: videoHost.bounds,
            anchor: try #require(videoHost.layer).anchorPoint,
            degrees: 180,
            scaleX: 2.0,
            scaleY: -2.0
        )
        #expect(CATransform3DEqualToTransform(try #require(videoHost.layer).transform, restoredExpected))
        #expect(videoHost.contentFilters.map(\.name) == ["CIColorControls"])
        #expect(overlay.contentFilters.isEmpty)
        #expect(CATransform3DIsIdentity(overlay.layer?.transform ?? CATransform3DIdentity))
    }

    @Test func bitmapSubtitlePlacementMapsIntoDisplayedVideoRectAndFollowsResize() throws {
        let overlay = EmbeddedSubtitleView(frame: NSRect(x: 0, y: 0, width: 800, height: 600))
        let imageView = try #require(overlay.subviews.compactMap { $0 as? NSImageView }.first)

        let cg = try #require(CGContext(data: nil, width: 16, height: 8, bitsPerComponent: 8,
                                        bytesPerRow: 0, space: CGColorSpaceCreateDeviceRGB(),
                                        bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
        cg.setFillColor(NSColor.white.cgColor)
        cg.fill(CGRect(x: 0, y: 0, width: 16, height: 8))
        let bitmapImage = NSImage(cgImage: try #require(cg.makeImage()), size: .zero)

        // Upper-left sign on a 1920x1080 subtitle canvas (5%..25% X, 5%..15% from top).
        let cue = SubtitlePart(1.0, 2.0, attributedString: nil)
        cue.image = bitmapImage
        cue.origin = CGPoint(x: 96, y: 54)
        cue.imageRect = CGRect(x: 96, y: 54, width: 384, height: 108)
        cue.canvasSize = CGSize(width: 1920, height: 1080)

        let track = StaticSubtitleTrack(parts: [cue])
        overlay.updateVideoPresentation(videoSize: CGSize(width: 1920, height: 1080), contentMode: .scaleAspectFit)
        overlay.update(track: track, time: 1.5)
        overlay.layoutSubtreeIfNeeded()

        // 16:9 video in 800x600 container => letterboxed video rect (0, 75, 800, 450).
        // Top of video is y=525; 5%..15% below top is y=457.5..502.5 (height 45).
        #expect(!overlay.isHidden)
        #expect(imageView.imageScaling == .scaleAxesIndependently)
        #expect(abs(imageView.frame.origin.x - 40) < 0.01)
        #expect(abs(imageView.frame.origin.y - 457.5) < 0.01)
        #expect(abs(imageView.frame.width - 160) < 0.01)
        #expect(abs(imageView.frame.height - 45) < 0.01)

        // Resize to pillarboxed 1200x450 => video rect (200, 0, 800, 450).
        overlay.setFrameSize(NSSize(width: 1200, height: 450))
        overlay.layoutSubtreeIfNeeded()
        #expect(abs(imageView.frame.origin.x - 240) < 0.01)
        #expect(abs(imageView.frame.origin.y - 382.5) < 0.01)
        #expect(abs(imageView.frame.width - 160) < 0.01)
        #expect(abs(imageView.frame.height - 45) < 0.01)

        // Resize to letterboxed 400x400 => video rect (0, 87.5, 400, 225).
        overlay.setFrameSize(NSSize(width: 400, height: 400))
        overlay.layoutSubtreeIfNeeded()
        #expect(abs(imageView.frame.origin.x - 20) < 0.01)
        #expect(abs(imageView.frame.origin.y - 278.75) < 0.01)
        #expect(abs(imageView.frame.width - 80) < 0.01)
        #expect(abs(imageView.frame.height - 22.5) < 0.01)

        // Missing canvasSize falls back to active videoSize cleanly.
        let videoCanvasCue = SubtitlePart(3.0, 4.0, attributedString: nil)
        videoCanvasCue.image = bitmapImage
        videoCanvasCue.imageRect = CGRect(x: 96, y: 54, width: 384, height: 108)
        videoCanvasCue.canvasSize = nil
        let videoCanvasTrack = StaticSubtitleTrack(parts: [videoCanvasCue])
        overlay.clear()
        overlay.update(track: videoCanvasTrack, time: 3.5)
        overlay.layoutSubtreeIfNeeded()
        #expect(abs(imageView.frame.origin.x - 20) < 0.01)
        #expect(abs(imageView.frame.origin.y - 278.75) < 0.01)

        // Missing imageRect (or missing canvas + video size) falls back safely to bottom-center.
        let fallbackCue = SubtitlePart(5.0, 6.0, attributedString: nil)
        fallbackCue.image = bitmapImage
        let fallbackTrack = StaticSubtitleTrack(parts: [fallbackCue])
        overlay.clear()
        overlay.update(track: fallbackTrack, time: 5.5)
        overlay.layoutSubtreeIfNeeded()
        #expect(imageView.imageScaling == .scaleProportionallyDown)
        #expect(imageView.imageAlignment == .alignBottom)
        #expect(abs(imageView.frame.origin.x - 0) < 0.01)
        #expect(abs(imageView.frame.origin.y - 99.5) < 0.01)
        #expect(abs(imageView.frame.width - 400) < 0.01)
        #expect(abs(imageView.frame.height - 213) < 0.01)

        // Degenerate canvas + video size also falls back safely without NaN/crash.
        let degenerate = EmbeddedSubtitleView.bitmapPlacement(
            imageRect: CGRect(x: 10, y: 10, width: 100, height: 40),
            canvasSize: nil,
            in: CGRect(x: 0, y: 0, width: 640, height: 360),
            videoSize: .zero,
            contentMode: .scaleAspectFit
        )
        #expect(!degenerate.placed)
        #expect(degenerate.frame == CGRect(x: 0, y: 12, width: 640, height: 348))
    }

    @Test func fallbackBitmapSubtitleStaysVisibleInAspectFillPortraitVideo() throws {
        let bounds = CGRect(x: 0, y: 0, width: 800, height: 450)
        let portraitVideo = CGSize(width: 1080, height: 1920)

        // Portrait video in Aspect Fill inside a landscape window produces an
        // uncropped videoRect extending far below y=0 (y ≈ -486.11).
        let uncropped = EmbeddedSubtitleView.displayedVideoRect(
            in: bounds,
            videoSize: portraitVideo,
            contentMode: .scaleAspectFill
        )
        #expect(uncropped.minY < -400)

        // Fallback bitmap cues (missing imageRect or degenerate canvas) must
        // anchor inside videoRect.intersection(bounds), never off-screen.
        let fallback = EmbeddedSubtitleView.bitmapPlacement(
            imageRect: nil,
            canvasSize: nil,
            in: bounds,
            videoSize: portraitVideo,
            contentMode: .scaleAspectFill
        )
        #expect(!fallback.placed)
        #expect(bounds.contains(fallback.frame))
        #expect(abs(fallback.frame.origin.x - 0) < 0.01)
        #expect(abs(fallback.frame.origin.y - 12) < 0.01)
        #expect(abs(fallback.frame.width - 800) < 0.01)
        #expect(abs(fallback.frame.height - 438) < 0.01)

        // Authored bitmap cues with valid canvas coordinates still map against
        // the full uncropped videoRect so signs stay locked to video pixels.
        let authored = EmbeddedSubtitleView.bitmapPlacement(
            imageRect: CGRect(x: 108, y: 960, width: 540, height: 96),
            canvasSize: portraitVideo,
            in: bounds,
            videoSize: portraitVideo,
            contentMode: .scaleAspectFill
        )
        #expect(authored.placed)
        let expectedScaleX = uncropped.width / portraitVideo.width
        let expectedScaleY = uncropped.height / portraitVideo.height
        let expectedY = uncropped.maxY - (960 + 96) * expectedScaleY
        #expect(abs(authored.frame.origin.x - 108 * expectedScaleX) < 0.01)
        #expect(abs(authored.frame.origin.y - expectedY) < 0.01)
        #expect(abs(authored.frame.width - 540 * expectedScaleX) < 0.01)
        #expect(abs(authored.frame.height - 96 * expectedScaleY) < 0.01)
    }

    @Test func pictureInPictureMatchesInlineAspectModesAndQuarterRotation() async throws {
        // 1. Unified layout math: forced 16:9 at 90°/270° stays 16:9 in both
        // inline and PiP, and Auto vs Cover diverge identically when container
        // aspect differs from video aspect.
        let landscapeVideo = CGSize(width: 1920, height: 1080)
        for rotation in [90, 270] {
            let pipSize = ApplePlayerView.preferredPiPDisplaySize(
                naturalSize: landscapeVideo,
                aspectMode: 1, // forced 16:9
                rotateDeg: rotation
            )
            #expect(abs((pipSize.width / pipSize.height) - (16.0 / 9.0)) < 0.001)

            let inlineLayout = ApplePlayerView.videoViewportLayout(
                containerBounds: CGRect(x: 0, y: 0, width: 640, height: 640),
                naturalSize: landscapeVideo,
                aspectMode: 1,
                rotateDeg: rotation
            )
            let pipLayout = ApplePlayerView.videoViewportLayout(
                containerBounds: CGRect(x: 0, y: 0, width: 320, height: 320),
                naturalSize: landscapeVideo,
                aspectMode: 1,
                rotateDeg: rotation
            )
            #expect(abs((inlineLayout.targetFrame.width / inlineLayout.targetFrame.height) - (16.0 / 9.0)) < 0.001)
            #expect(abs((pipLayout.targetFrame.width / pipLayout.targetFrame.height) - (16.0 / 9.0)) < 0.001)
            #expect(inlineLayout.contentMode == .scaleToFill)
            #expect(pipLayout.contentMode == .scaleToFill)
            // Single rotation swap on hostFrame: unrotated host is 9:16 so 90°/270° lands on 16:9.
            #expect(abs(inlineLayout.hostFrame.width - inlineLayout.targetFrame.height) < 0.01)
            #expect(abs(inlineLayout.hostFrame.height - inlineLayout.targetFrame.width) < 0.01)
            #expect(abs(pipLayout.hostFrame.width - pipLayout.targetFrame.height) < 0.01)
            #expect(abs(pipLayout.hostFrame.height - pipLayout.targetFrame.width) < 0.01)
        }

        // Auto vs Cover on a square container for a 16:9 video must match between inline and PiP.
        let autoLayout = ApplePlayerView.videoViewportLayout(
            containerBounds: CGRect(x: 0, y: 0, width: 320, height: 320),
            naturalSize: landscapeVideo,
            aspectMode: 0,
            rotateDeg: 0
        )
        let coverLayout = ApplePlayerView.videoViewportLayout(
            containerBounds: CGRect(x: 0, y: 0, width: 320, height: 320),
            naturalSize: landscapeVideo,
            aspectMode: 2,
            rotateDeg: 0
        )
        #expect(autoLayout.contentMode == .scaleAspectFit)
        #expect(coverLayout.contentMode == .scaleAspectFill)

        // 2. Live inline <-> PiP transition test with KSMEPlayer.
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

        // Forced 16:9 at 90° rotation must stay 16:9 inline, in PiP, and on return inline.
        view.setAspectMode(mode: 1)
        view.setVideoTransform(rotateDeg: 90, flipH: false, flipV: false, zoom: 1.0)
        view.layoutSubtreeIfNeeded()
        let videoHost = try #require(renderer.superview)
        #expect(player.contentMode == .scaleToFill)
        // Host frame is rotated 90°, so its displayed footprint is height x width => 16:9.
        #expect(abs((videoHost.frame.height / videoHost.frame.width) - (16.0 / 9.0)) < 0.02)

        try view.togglePictureInPicture()
        let panel = try #require(renderer.window as? PictureInPicturePanel)
        let content = try #require(panel.contentView)
        content.layoutSubtreeIfNeeded()
        #expect(abs((content.bounds.width / content.bounds.height) - (16.0 / 9.0)) < 0.02,
                "Forced 16:9 at 90° must open PiP at 16:9, not 9:16")
        #expect(player.contentMode == .scaleToFill)
        #expect(abs((videoHost.frame.height / videoHost.frame.width) - (16.0 / 9.0)) < 0.02)

        // Switching to Auto vs Cover in PiP with a mismatched panel aspect must
        // preserve fit (Auto) vs fill (Cover) identically to inline.
        view.setVideoTransform(rotateDeg: 0, flipH: false, flipV: false, zoom: 1.0)
        view.setAspectMode(mode: 0) // Auto
        panel.setContentSize(NSSize(width: 240, height: 360))
        content.layoutSubtreeIfNeeded()
        #expect(player.contentMode == .scaleAspectFit, "Auto mode in PiP must fit when aspect ratios differ")

        view.setAspectMode(mode: 2) // Cover
        panel.setContentSize(NSSize(width: 240, height: 360))
        content.layoutSubtreeIfNeeded()
        #expect(player.contentMode == .scaleAspectFill, "Cover mode in PiP must fill")

        // Restoring inline preserves Cover and Auto identically.
        panel.close()
        view.setFrameSize(NSSize(width: 240, height: 360))
        view.layoutSubtreeIfNeeded()
        #expect(player.contentMode == .scaleAspectFill)
        view.setAspectMode(mode: 0)
        view.layoutSubtreeIfNeeded()
        #expect(player.contentMode == .scaleAspectFit)
    }

    @Test func avPlayerSnapshotPreservesSubtitleAcrossLoopAndHandlesUnconfiguredGapCommands() async throws {
        let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        defer { try? view.close() }
        var req = request(engine: "avplayer")
        req.loopFile = true
        req.autoPlay = false
        req.rate = 2.0
        try view.open(req: req)
        let layer = try #require(view.playerLayer)
        let avPlayer = try #require(layer.player as? KSAVPlayer)
        layer.prepareToPlay()
        try await waitFor("AVPlayer ready with subtitle track") {
            avPlayer.isReadyToPlay && !view.snapshot().subtitleTracks.isEmpty
        }
        let item1 = try #require(avPlayer.player.currentItem)
        let group1 = try #require(try await item1.asset.loadMediaSelectionGroup(for: .legible))
        #expect(avPlayer.player.items().count == 1, "Subtitle-bearing AVPlayer must loop on a single configured item")
        let initialTracks = view.snapshot().subtitleTracks
        let firstSub = try #require(initialTracks.first)
        #expect(!firstSub.selected)
        #expect(item1.currentMediaSelection.selectedMediaOption(in: group1) == nil)

        // Select the embedded subtitle and verify snapshot matches AVPlayerItem selection.
        view.selectSubtitleTrack(trackID: firstSub.id)
        try await waitFor("AVPlayer subtitle selected") {
            item1.currentMediaSelection.selectedMediaOption(in: group1) != nil
        }
        #expect(view.snapshot().subtitleTracks.first(where: { $0.id == firstSub.id })?.selected == true)

        // Play through a full loop wrap and verify the single configured item
        // keeps the selected subtitle in both AVPlayerItem and snapshot.
        view.play()
        try await waitFor("AVPlayer completes loop 1") { layer.loopCount >= 1 }
        view.pause()
        #expect(avPlayer.player.currentItem === item1)
        #expect(item1.currentMediaSelection.selectedMediaOption(in: group1) != nil)
        let loopedSnap = view.snapshot()
        #expect(loopedSnap.subtitleTracks.first(where: { $0.id == firstSub.id })?.selected == true)

        // Swapping to an incoming item while tracks(.subtitle) is empty: issuing
        // Off through ApplePlayerView during the gap must take effect when
        // configuration completes (not revert to the old selection).
        let swapped = AVPlayerItem(asset: item1.asset)
        avPlayer.player.replaceCurrentItem(with: swapped)
        try #require(avPlayer.tracks(mediaType: .subtitle).isEmpty)
        view.selectSubtitleTrack(trackID: -1)
        try await waitFor("swapped item configured with Off") {
            avPlayer.player.currentItem === swapped && !avPlayer.tracks(mediaType: .subtitle).isEmpty
        }
        let swappedGroup = try #require(try await swapped.asset.loadMediaSelectionGroup(for: .legible))
        #expect(swapped.currentMediaSelection.selectedMediaOption(in: swappedGroup) == nil)
        #expect(view.snapshot().subtitleTracks.allSatisfy { !$0.selected })

        // Mutating AVPlayerItem selection directly must invalidate the snapshot cache too.
        let playableOpt = swappedGroup.options.first { $0.isPlayable }
        let defaultOpt = try #require(playableOpt)
        swapped.select(defaultOpt, in: swappedGroup)
        try await waitFor("snapshot observes direct item selection") {
            view.snapshot().subtitleTracks.contains(where: \.selected)
        }
        swapped.select(nil, in: swappedGroup)
        try await waitFor("snapshot observes direct item deselection") {
            view.snapshot().subtitleTracks.allSatisfy { !$0.selected }
        }
    }

    @Test func hlsDiscontinuitySubtitlesStaySyncedDuringPlaybackAndSeek() async throws {
        let fixturesDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures")
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("appleplayer-hls-sub-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        for name in ["hls-dvb-reset-first.ts", "hls-dvb-reset-second.ts"] {
            try FileManager.default.copyItem(
                at: fixturesDir.appendingPathComponent(name),
                to: tempDir.appendingPathComponent(name)
            )
        }
        let playlistURL = tempDir.appendingPathComponent("vod.m3u8")
        let playlist = """
        #EXTM3U
        #EXT-X-TARGETDURATION:2
        #EXTINF:2.0,
        hls-dvb-reset-first.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:2.0,
        hls-dvb-reset-second.ts
        #EXT-X-ENDLIST

        """
        try Data(playlist.utf8).write(to: playlistURL)

        let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        defer { try? view.close() }
        try view.open(req: request(url: playlistURL.path, engine: "ksplayer", rate: 1.0))
        let layer = try #require(view.playerLayer)
        layer.prepareToPlay()
        try await waitFor("HLS MEPlayer to prepare") { layer.player.isReadyToPlay }

        let overlay = try #require(view.subviews.compactMap { $0 as? EmbeddedSubtitleView }.first)
        let imageView = try #require(overlay.subviews.compactMap { $0 as? NSImageView }.first)
        let track = try #require(layer.player.tracks(mediaType: .subtitle).first)

        func bitmapCueColor(_ image: NSImage?) -> String {
            guard let image,
                  let cg = image.cgImage(forProposedRect: nil, context: nil, hints: nil)
            else { return "none" }
            var rgba = [UInt8](repeating: 0, count: 4)
            guard let ctx = CGContext(
                data: &rgba, width: 1, height: 1, bitsPerComponent: 8, bytesPerRow: 4,
                space: CGColorSpaceCreateDeviceRGB(),
                bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
            ) else { return "none" }
            ctx.draw(cg, in: CGRect(x: 0, y: 0, width: 1, height: 1))
            if rgba[1] > 150 && rgba[1] > rgba[0] + 50 { return "green" }
            if rgba[0] > 150 && rgba[0] > rgba[1] + 50 { return "red" }
            if rgba[2] > 150 && rgba[2] > rgba[1] + 50 { return "blue" }
            return "other(\(rgba[0]),\(rgba[1]),\(rgba[2]),\(rgba[3]))"
        }

        // 1. Continuous playback across #EXT-X-DISCONTINUITY:
        //    segment 1 bitmap cue (non-green) at ~0.4..1.6s, segment 2 bitmap cue (green)
        //    at continuous ~2.4..3.6s after the raw PTS resets to 1.4s.
        view.selectSubtitleTrack(trackID: Int(track.trackID))
        view.play()
        try await waitFor("segment 1 DVB cue (t=\(layer.player.currentPlaybackTime), state=\(layer.player.playbackState), color=\(bitmapCueColor(imageView.image)), hidden=\(overlay.isHidden))") {
            !overlay.isHidden && imageView.image != nil && bitmapCueColor(imageView.image) != "green"
        }
        let seg1Color = bitmapCueColor(imageView.image)
        try await waitFor("segment 2 DVB cue at continuous playlist time (t=\(layer.player.currentPlaybackTime), state=\(layer.player.playbackState), color=\(bitmapCueColor(imageView.image)), hidden=\(overlay.isHidden))") {
            !overlay.isHidden
                && layer.player.currentPlaybackTime >= 2.2
                && bitmapCueColor(imageView.image) == "green"
        }
        #expect(seg1Color != "green")

        // 2. Seeking directly across the discontinuity boundary into segment 2's cue:
        view.seek(posSec: 2.6)
        view.play()
        try await waitFor("segment 2 DVB cue after seeking across HLS discontinuity (t=\(layer.player.currentPlaybackTime), state=\(layer.player.playbackState), color=\(bitmapCueColor(imageView.image)), hidden=\(overlay.isHidden))") {
            layer.player.playbackState != .seeking
                && layer.player.currentPlaybackTime >= 2.4
                && !overlay.isHidden
                && bitmapCueColor(imageView.image) == "green"
        }
    }

    @Test func inBandClosedCaptionsAppearUnselectedAndToggleInPicker() async throws {
        let ccURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/cea608-only.mp4")

        let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        defer { try? view.close() }
        try view.open(req: request(url: ccURL.path, engine: "ksplayer", rate: 0.5))
        let layer = try #require(view.playerLayer)
        layer.prepareToPlay()
        try await waitFor("in-band CEA-608 track to appear in snapshot") {
            layer.player.isReadyToPlay && !view.snapshot().subtitleTracks.isEmpty
        }

        let overlay = try #require(view.subviews.compactMap { $0 as? EmbeddedSubtitleView }.first)
        let label = try #require(overlay.subviews.compactMap { $0 as? NSTextField }.first)
        let initialTracks = view.snapshot().subtitleTracks
        #expect(initialTracks.count == 1)
        let ccTrack = try #require(initialTracks.first)
        #expect(!ccTrack.selected, "In-band CEA-608 track must be unselected while autoSelectEmbedSubtitle is off")
        #expect(ccTrack.id >= Int(FFmpegAssetTrack.closedCaptionsTrackIDBase))
        #expect(ccTrack.codec == "eia_608")
        #expect(overlay.isHidden)

        // Manual selection enables the in-band caption track and displays its cue.
        view.selectSubtitleTrack(trackID: ccTrack.id)
        #expect(view.snapshot().subtitleTracks.first?.selected == true)
        #expect(view.snapshot().subtitleTracks.first?.id == ccTrack.id)
        view.play()
        try await waitFor("in-band CEA-608 caption cue (t=\(layer.player.currentPlaybackTime), state=\(layer.player.playbackState), snap=\(view.snapshot().state), label=\(label.stringValue), hidden=\(overlay.isHidden))") {
            !overlay.isHidden && label.stringValue.contains("HELLO CC")
        }

        // Deselecting clears and hides the caption cue cleanly.
        view.selectSubtitleTrack(trackID: -1)
        #expect(view.snapshot().subtitleTracks.first?.selected == false)
        #expect(overlay.isHidden && label.stringValue.isEmpty)
        view.player(layer: layer, currentTime: 0.5, totalTime: 2)
        #expect(overlay.isHidden && label.stringValue.isEmpty)
    }

    @Test func adaptiveVideoSwitchKeepsSelectedClosedCaptionsEnabledAndRendering() async throws {
        let ccURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/cea608-only.mp4")

        let view = ApplePlayerView(frame: NSRect(x: 0, y: 0, width: 640, height: 360))
        defer { try? view.close() }
        try view.open(req: request(url: ccURL.path, engine: "ksplayer", rate: 0.5))
        let layer = try #require(view.playerLayer)
        let mePlayer = try #require(layer.player as? KSMEPlayer)
        layer.prepareToPlay()
        try await waitFor("in-band CEA-608 track discovery before variant switch") {
            layer.player.isReadyToPlay && !view.snapshot().subtitleTracks.isEmpty
        }

        let overlay = try #require(view.subviews.compactMap { $0 as? EmbeddedSubtitleView }.first)
        let label = try #require(overlay.subviews.compactMap { $0 as? NSTextField }.first)
        let initialCC = try #require(view.snapshot().subtitleTracks.first)
        view.selectSubtitleTrack(trackID: initialCC.id)
        try await waitFor("initial CEA-608 selection seek to settle") {
            layer.player.playbackState != .seeking && view.snapshot().subtitleTracks.first?.selected == true
        }
        view.pause()

        // Simulate an adaptive video variant switch: the previously active video
        // track is disabled and a new variant video track (sharing the item's
        // ClosedCaptionsRegistry) takes over.
        let activeVideo = try #require(mePlayer.tracks(mediaType: .video).first as? FFmpegAssetTrack)
        let sharedRegistry = try #require(activeVideo.closedCaptionsRegistry)
        let sharedCC = try #require(activeVideo.closedCaptionsTrack)

        let secondVariant = try #require(FFmpegAssetTrack(codecpar: activeVideo.codecpar.pointee))
        secondVariant.closedCaptionsRegistry = sharedRegistry
        secondVariant.timebase = activeVideo.timebase
        secondVariant.startTime = activeVideo.startTime
        defer { secondVariant.detachStream() }

        activeVideo.isEnabled = false
        secondVariant.isEnabled = true

        // Without re-selecting subtitles, the picker must still expose the exact
        // same selected CEA-608 track and the overlay must render cues emitted
        // by the new variant's decoder.
        let tracksAfterSwitch = view.snapshot().subtitleTracks
        #expect(tracksAfterSwitch.count == 1)
        #expect(tracksAfterSwitch.first?.id == initialCC.id)
        #expect(tracksAfterSwitch.first?.selected == true)
        #expect(secondVariant.closedCaptionsTrack === sharedCC)
        #expect(sharedCC.isEnabled)

        sharedCC.subtitle?.outputRenderQueue.flush()
        let variantCue = SubtitlePart(4.0, 5.0, attributedString: NSAttributedString(string: "VARIANT 2 CC"))
        sharedCC.subtitle?.outputRenderQueue.push(SubtitleFrame(part: variantCue, timebase: sharedCC.timebase))
        view.player(layer: layer, currentTime: 4.2, totalTime: 10)
        #expect(!overlay.isHidden && label.stringValue == "VARIANT 2 CC")
    }

    private func request(url: String? = nil, engine: String, rate: Double = 0.5) -> OpenRequest {
        let resolved = url ?? URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/loop-subtitles.mp4").path
        return OpenRequest(url: resolved, engine: engine, userAgent: "", referer: "", preferredDPI: "",
                           timeoutSec: 0, forceAVSync: false, hardwareDecode: false, secondOpen: false,
                           miniBufferSec: 0.2, autoDeinterlace: false, deinterlaceDoubleRate: false,
                           rtspOverTCP: false, audioDelayMs: 0, qualityEnhance: false, frameInterp: false,
                           aspectMode: 0, autoPlay: false, volume: 0, muted: true, rate: rate,
                           videoRotateDeg: 0, videoFlipH: false, videoFlipV: false, videoZoom: 1,
                           videoBrightness: 0, videoContrast: 0, videoSaturation: 0,
                           loopFile: false, abLoopA: -1, abLoopB: -1)
    }

    private func waitFor(_ description: @autoclosure () -> String, until condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while !condition() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description())")
            try await Task.sleep(for: .milliseconds(10))
        }
    }
}

private final class StaticSubtitleTrack: SubtitleInfo {
    let subtitleID = UUID().uuidString
    let name = "Static"
    var delay: TimeInterval = 0
    var isEnabled = true
    private let parts: [SubtitlePart]

    init(parts: [SubtitlePart]) {
        self.parts = parts
    }

    func search(for time: TimeInterval) -> [SubtitlePart] {
        parts.filter { $0 == time }
    }
}
