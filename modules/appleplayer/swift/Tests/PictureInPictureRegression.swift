// Run from modules/appleplayer/swift after swift test -c debug builds the objects.
// debug="$PWD/.build/debug"
// maps="$PWD/.build/out/Intermediates.noindex/GeneratedModuleMaps"
// frameworks=()
// for f in "$debug"/*.framework; do frameworks+=(-framework "$(basename "$f" .framework)"); done
// xcrun swiftc -swift-version 5 -parse-as-library -I "$debug" -F "$debug" -L "$debug" \
//   -Xcc "-fmodule-map-file=$maps/FFmpegKit.modulemap" -Xcc "-fmodule-map-file=$maps/DisplayCriteria.modulemap" \
//   "$debug"/{Appleplayer,KSPlayer,FFmpegKit,DisplayCriteria}.o "${frameworks[@]}" \
//   -lMoltenVK -lbz2 -lc++ -lexpat -liconv -lresolv -lxml2 -lz \
//   -framework DiskArbitration -framework IOKit -framework Security -framework VideoToolbox \
//   Tests/PictureInPictureRegression.swift -o .build/kankan-pip-test
// .build/kankan-pip-test /absolute/path/to/a-16x9-clip.mp4
// Use a clip at least 15 seconds long and run in a logged-in macOS session.
import AppKit
import Appleplayer
import AVFoundation

private struct RegressionFailure: Error, CustomStringConvertible {
    let description: String
    init(_ description: String) { self.description = description }
}

@MainActor
@main
struct PictureInPictureRegression {
    static func main() {
        guard CommandLine.arguments.count == 2 else {
            fputs("Usage: kankan-pip-test /path/to/clip.mp4\n", stderr)
            exit(2)
        }
        let app = NSApplication.shared
        app.setActivationPolicy(.accessory)
        Task { @MainActor in
            do {
                try await verify(url: CommandLine.arguments[1])
                print("PASS: Picture in Picture regression")
                exit(0)
            } catch {
                fputs("FAIL: \(error)\n", stderr)
                exit(1)
            }
        }
        app.run()
    }

    static func verify(url: String) async throws {
        let player = makePlayer()
        let window = NSWindow(contentRect: CGRect(x: 100, y: 140, width: 960, height: 540),
                              styleMask: [.titled, .closable], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = player
        window.makeKeyAndOrderFront(nil)
        defer {
            try? player.close()
            window.close()
        }
        let request = OpenRequest(url: url, engine: "ksplayer", userAgent: "", referer: "",
                                  preferredDPI: "", timeoutSec: 0, forceAVSync: false, hardwareDecode: true,
                                  secondOpen: false, miniBufferSec: 0.2, autoDeinterlace: false,
                                  deinterlaceDoubleRate: false, rtspOverTCP: false, audioDelayMs: 0,
                                  qualityEnhance: false, frameInterp: false, aspectMode: 0, autoPlay: true,
                                  volume: 0, muted: true, rate: 1,
                                  videoRotateDeg: 0, videoFlipH: false, videoFlipV: false, videoZoom: 1,
                                  videoBrightness: 0, videoContrast: 0, videoSaturation: 0,
                                  loopFile: false, abLoopA: -1, abLoopB: -1)
        try player.open(req: request)
        try await waitFor("KSPlayer video readiness") {
            player.snapshot().piPSupported && player.snapshot().positionSec > 0
        }
        guard let inlineLayer = displayLayer(in: player) else { throw RegressionFailure("Missing inline display layer") }
        try verifyGeometry(inlineLayer, expected: player.bounds, stage: "inline")

        // Start paused so restore and close must preserve both playback state and renderer.
        player.pause()
        try player.togglePictureInPicture()
        try await waitFor("PiP window open") { player.snapshot().piPActive }
        guard let panel = NSApp.windows.first(where: { $0 !== window && $0.isVisible && $0 is NSPanel }),
              let content = panel.contentView,
              let renderer = content.subviews.first(where: { !($0 is NSControl) }) else {
            throw RegressionFailure("Missing visible PiP window or renderer")
        }
        print("open panel=\(type(of: panel)) content=\(content.bounds) renderer=\(renderer.frame)")
        try require(renderer.frame == content.bounds, "PiP renderer is \(renderer.frame) inside \(content.bounds)")
        try require(displayLayer(in: content) === inlineLayer, "PiP must host the same display layer")
        try verifyGeometry(inlineLayer, expected: content.bounds, stage: "PiP open")

        for width: CGFloat in [400, 448, 496, 320] {
            panel.setContentSize(CGSize(width: width, height: width * 9 / 16))
            try await Task.sleep(nanoseconds: 40_000_000)
            try require(renderer.frame == content.bounds, "Renderer did not follow panel resize to \(content.bounds)")
            try verifyGeometry(inlineLayer, expected: content.bounds, stage: "PiP resize")
        }

        try press("Play", in: content)
        try await waitFor("PiP play action") { player.snapshot().state == "playing" }
        try press("Pause", in: content)
        try await waitFor("PiP pause action") { player.snapshot().state == "paused" }

        window.orderOut(nil)
        try press("Restore to Player Window", in: content)
        try require(window.isVisible && !panel.isVisible, "Restore should show the source window and close PiP")
        try require(!player.snapshot().piPActive && player.snapshot().piPSupported, "Restore should clear PiP active state")
        try require(player.snapshot().state == "paused", "Restore changed playback state")
        try require(displayLayer(in: player) === inlineLayer, "Restore did not return the original renderer")
        try verifyGeometry(inlineLayer, expected: player.bounds, stage: "inline restored")

        try player.togglePictureInPicture()
        guard let secondPanel = NSApp.windows.first(where: { $0 !== window && $0.isVisible && $0 is NSPanel }),
              let secondContent = secondPanel.contentView else { throw RegressionFailure("Missing reopened PiP window") }
        try press("Close Picture in Picture", in: secondContent)
        try require(!secondPanel.isVisible && !player.snapshot().piPActive, "Close did not clear PiP")
        try require(player.snapshot().state == "paused", "Close changed playback state")
        try require(displayLayer(in: player) === inlineLayer, "Close did not return the original renderer")

        try player.togglePictureInPicture()
        try player.open(req: request)
        try require(!player.snapshot().piPActive, "Replacing playback left PiP active")
        try await waitFor("replacement video readiness") {
            player.snapshot().piPSupported && player.snapshot().positionSec > 0
        }
        try player.togglePictureInPicture()
        player.stop()
        try require(!player.snapshot().piPActive && !player.snapshot().piPSupported, "Stop left PiP available")
        try require(!NSApp.windows.contains { $0 !== window && $0.isVisible && $0 is NSPanel }, "Stop left a floating panel")
    }

    private static func displayLayer(in view: NSView) -> AVSampleBufferDisplayLayer? {
        func find(in layer: CALayer) -> AVSampleBufferDisplayLayer? {
            if let display = layer as? AVSampleBufferDisplayLayer { return display }
            return layer.sublayers?.lazy.compactMap { find(in: $0) }.first
        }
        if let root = view.layer, let display = find(in: root) { return display }
        return view.subviews.lazy.compactMap { displayLayer(in: $0) }.first
    }

    private static func verifyGeometry(_ layer: CALayer, expected: CGRect, stage: String) throws {
        print("\(stage) viewport=\(expected) frame=\(layer.frame) bounds=\(layer.bounds) position=\(layer.position)")
        let anchor = CGPoint(x: expected.minX + expected.width * layer.anchorPoint.x,
                             y: expected.minY + expected.height * layer.anchorPoint.y)
        try require(layer.frame == expected && layer.bounds == CGRect(origin: .zero, size: expected.size) &&
                    layer.position == anchor, "Video layer geometry mismatch at \(stage)")
    }

    private static func press(_ title: String, in content: NSView) throws {
        guard let button = content.subviews.compactMap({ $0 as? NSButton }).first(where: { $0.toolTip == title }),
              button.sendAction(button.action, to: button.target) else {
            throw RegressionFailure("PiP control unavailable: \(title)")
        }
    }

    private static func waitFor(_ stage: String, until predicate: () -> Bool) async throws {
        let deadline = Date().addingTimeInterval(8)
        while !predicate() {
            guard Date() < deadline else { throw RegressionFailure("Timed out waiting for \(stage)") }
            try await Task.sleep(nanoseconds: 20_000_000)
        }
    }

    private static func require(_ condition: @autoclosure () -> Bool, _ description: String) throws {
        guard condition() else { throw RegressionFailure(description) }
    }
}
