import AppKit
import AVFoundation
import AVKit
import Combine
import CoreImage
import CoreMedia
import Foundation
import ImageIO
import KSPlayer
import UniformTypeIdentifiers

/// safeRoundedInt converts a fractional pixel size or sample rate to `Int`
/// without ever trapping.
///
/// `Int(_:)` traps (SIGTRAP) when the value is NaN, infinite or outside the
/// representable `Int` range, and AVFoundation happily reports
/// `Double.infinity`/`Double.nan` in `naturalSize` and in stream descriptions
/// while a stream is opening or after a broken live HLS playlist. A single
/// non-finite thumbnail size used to crash the whole app, so every
/// `Int(Double)` conversion on engine-reported geometry goes through here.
func safeRoundedInt(_ value: Double) -> Int {
    guard value.isFinite else { return 0 }
    let rounded = value.rounded()
    // The exact initializer rejects 2^63 while preserving its predecessor.
    return Int(exactly: rounded) ?? (rounded.sign == .minus ? .min : .max)
}

/// safeInt64 converts an engine-reported bitrate/size to `Int64` without
/// trapping: non-finite values become 0 and out-of-range values clamp to the
/// representable `Int64` bounds.
func safeInt64(_ value: Double) -> Int64 {
    guard value.isFinite else { return 0 }
    let truncated = value.rounded(.towardZero)
    return Int64(exactly: truncated) ?? (truncated.sign == .minus ? .min : .max)
}

private func clampedRate(_ rate: Double) -> Double {
    guard rate.isFinite, rate > 0 else { return 1.0 }
    return max(0.25, min(4.0, rate))
}

private func clampedVolume(_ volume: Double) -> Double {
    guard volume.isFinite else { return 1.0 }
    return max(0.0, min(2.0, volume))
}

/// clampedZoom keeps the free zoom inside the engine's supported 50%-300%.
private func clampedZoom(_ zoom: Double) -> Double {
    guard zoom.isFinite, zoom > 0 else { return 1.0 }
    return max(0.5, min(3.0, zoom))
}

/// clampedPercent bounds one color-equalizer component to -100...+100.
private func clampedPercent(_ value: Int) -> Int {
    max(-100, min(100, value))
}

func videoColorFilterValues(brightness: Int, contrast: Int, saturation: Int, enhanced: Bool)
    -> (brightness: Float, contrast: Float, saturation: Float)
{
    let contrastBase: Float = enhanced ? 1.06 : 1.0
    let saturationBase: Float = enhanced ? 1.05 : 1.0
    return (
        Float(brightness) / 200,
        contrastBase * max(0.25, min(2, 1 + Float(contrast) / 100 * 0.75)),
        saturationBase * max(0, min(2, 1 + Float(saturation) / 100))
    )
}

func centeredVideoTransform(bounds: CGRect, anchor: CGPoint, degrees: Int, scaleX: CGFloat, scaleY: CGFloat) -> CATransform3D {
    // Core Animation applies the transform relative to the layer's anchor.
    let x = bounds.width * (0.5 - anchor.x)
    let y = bounds.height * (0.5 - anchor.y)
    var transform = CATransform3DMakeTranslation(x, y, 0)
    transform = CATransform3DRotate(transform, -CGFloat(degrees) * .pi / 180, 0, 0, 1)
    transform = CATransform3DScale(transform, scaleX, scaleY, 1)
    return CATransform3DTranslate(transform, -x, -y, 0)
}

/// normalizedRotation snaps a quarter turn into {0, 90, 180, 270}.
private func normalizedRotation(_ degrees: Int) -> Int {
    let normalized = ((degrees % 360) + 360) % 360
    return Int((Double(normalized) / 90.0).rounded()) % 4 * 90
}

/// Telemetry counters can contain negative sentinels or exceed the snapshot's range.
func addTelemetryCount<T: FixedWidthInteger>(_ total: T, _ count: T) -> T {
    let (sum, overflow) = total.addingReportingOverflow(max(0, count))
    return overflow ? .max : sum
}

@MainActor
public func makePlayer() -> any Player {
    KSOptions.logLevel = .warning
    KSOptions.isPipPopViewController = false
    KSOptions.useSystemHTTPProxy = false
    return ApplePlayerView()
}

private enum ApplePlayerBridgeError: LocalizedError {
    case invalidURL
    case pipUnavailable

    var errorDescription: String? {
        switch self {
        case .invalidURL:
            return "invalid media URL"
        case .pipUnavailable:
            return "Picture in Picture is not ready for the active stream"
        }
    }
}

// The AirPlay route picker is kept invisible and only used as a click-through
// target for `performClick`; returning nil from hitTest keeps it from acting
// as an invisible click-blocker over the Go overlays beneath it.
private final class PassThroughRoutePickerView: AVRoutePickerView {
    override func hitTest(_ point: NSPoint) -> NSView? {
        nil
    }
}

/// KSPlayer's embedded-track search consumes matching frames. Keep the visible
/// parts between clock ticks until they expire or a replacement arrives (including an
/// empty bitmap clear frame).
@MainActor
final class EmbeddedSubtitleView: NSView {
    private let label = NSTextField(wrappingLabelWithString: "")
    private let bitmap = NSImageView()
    private var parts: [SubtitlePart] = []

    override init(frame: NSRect) {
        super.init(frame: frame)
        isHidden = true
        label.alignment = .center
        label.font = .systemFont(ofSize: 24, weight: .semibold)
        label.textColor = .white
        let shadow = NSShadow()
        shadow.shadowColor = .black
        shadow.shadowBlurRadius = 3
        label.shadow = shadow
        bitmap.imageScaling = .scaleProportionallyDown
        bitmap.imageAlignment = .alignBottom
        for child in [bitmap, label] {
            child.translatesAutoresizingMaskIntoConstraints = false
            addSubview(child)
        }
        let area = safeAreaLayoutGuide
        NSLayoutConstraint.activate([
            label.centerXAnchor.constraint(equalTo: area.centerXAnchor),
            label.widthAnchor.constraint(lessThanOrEqualTo: area.widthAnchor, multiplier: 0.94),
            label.bottomAnchor.constraint(equalTo: area.bottomAnchor, constant: -12),
            bitmap.leadingAnchor.constraint(equalTo: area.leadingAnchor),
            bitmap.trailingAnchor.constraint(equalTo: area.trailingAnchor),
            bitmap.topAnchor.constraint(equalTo: area.topAnchor),
            bitmap.bottomAnchor.constraint(equalTo: label.bottomAnchor),
        ])
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) has not been implemented") }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }

    func update(track: any SubtitleInfo, time: TimeInterval) {
        let cueTime = time - track.delay
        var visible = parts.filter { $0 == cueTime }
        for next in track.search(for: cueTime) {
            // FFmpeg emits a new picture (or an empty frame) to end an
            // open-ended bitmap cue. Finite text cues may legitimately overlap.
            visible.removeAll { $0.end == .infinity && $0.start < next.start }
            if next.text?.length ?? 0 > 0 || next.image != nil {
                visible.append(next)
            } else {
                visible.removeAll()
            }
        }
        guard !visible.elementsEqual(parts, by: { $0 === $1 }) else { return }
        parts = visible
        let text = NSMutableAttributedString()
        for part in visible {
            if let line = part.text, line.length > 0 {
                if text.length > 0 { text.append(NSAttributedString(string: "\n")) }
                text.append(line)
            }
        }
        label.attributedStringValue = text
        bitmap.image = visible.last(where: { $0.image != nil })?.image
        isHidden = visible.isEmpty
    }

    func clear() {
        parts.removeAll()
        bitmap.image = nil
        label.stringValue = ""
        isHidden = true
    }
}

@MainActor
final class VideoHostView: NSView {
    var reapplyTransform: (() -> Void)?

    override func layout() {
        super.layout()
        reapplyTransform?()
    }

    override func viewDidChangeBackingProperties() {
        super.viewDidChangeBackingProperties()
        reapplyTransform?()
    }
}

@MainActor
final class ApplePlayerView: NSView, Player {
    private let videoHostView = VideoHostView(frame: .zero)
    private(set) var playerLayer: KSPlayerLayer?
    private let embeddedSubtitles = EmbeddedSubtitleView(frame: .zero)
    private weak var selectedEmbeddedTrack: (any SubtitleInfo)?
    private var currentOptions: KSOptions?
    private var currentRequest: OpenRequest?

    private var stateString: String = "idle"
    private var lastError: String = ""
    private var lastHTTPStatus: Int = 0
    private var currentPosition: Double = 0
    private var currentDuration: Double = 0
    private var bufferingProgress: Double = 0

    private var desiredVolume: Double = 1.0
    private var desiredMuted: Bool = false
    private var desiredRate: Double = 1.0
    /// Whether playback should be running, independent of the transient engine
    /// state. A deferred seek issued while the engine is still `"ready"`
    /// (before the first frame) is a resume/restart, so the intent must outlive
    /// `stateString`, which is momentarily neither "playing" nor "buffering".
    private var desiredPlaying = false
    private var aspectMode: Int = 0
    private var audioDelayMs: Int = 0
    private var qualityEnhance: Bool = false
    private var frameInterp: Bool = false

    /// Session-local picture geometry and color equalizer. They are applied to
    /// `videoHostView.layer` / `contentFilters` and never persisted.
    private var videoRotateDeg = 0
    private var videoFlipH = false
    private var videoFlipV = false
    private var videoZoom = 1.0
    private var videoBrightness = 0
    private var videoContrast = 0
    private var videoSaturation = 0
    /// Loop and A-B loop state, mirrored from Go. The A-B timer is armed only
    /// while a range exists and playback is running.
    private var loopFileEnabled = false
    private(set) var abLoopA: Double = -1
    private(set) var abLoopB: Double = -1
    private(set) var abLoopTimer: Timer?
    private var abLoopLastSeekAt: TimeInterval = 0
    /// Bookkeeping for the AVPlayer HLS boost limitation in the snapshot.
    private var volumeBoostSupported = false

    private var pollTimer: Timer?
    var isPolling: Bool { pollTimer != nil }
    private var pollingSeek: UUID?
    private var nextListenerID: UInt64 = 1
    private var listeners: [UInt64: @Sendable (PlayerSnapshot) -> Void] = [:]
    private var closed = false
    private var chromeHidden = false
    /// chromeGeneration invalidates in-flight traffic-light fade completions
    /// when the HUD is toggled again before the previous fade finished.
    private var chromeGeneration = 0
    /// observedBitrateEMA smooths AVPlayer's observedBitrate when the engine
    /// has not indicated a rendition bitrate yet.
    private var observedBitrateEMA: Double = 0
    private weak var accessLogItem: AVPlayerItem?
    private var completedEvents = 0
    private var completedBytes: Int64 = 0
    private var completedDrops = 0
    private var airPlayPicker: AVRoutePickerView?
    private var pipPanel: PictureInPicturePanel? {
        didSet { playerLayer?.isPictureInPictureActive = pipPanel != nil }
    }
    /// Observes AVKit's PiP window while the snapshot timer is paused.
    private var pipActiveCancellable: AnyCancellable?

    private struct CachedTrackMetadata {
        let playerID: ObjectIdentifier
        let generation: UInt64
        let videoTrackID: Int32?
        let avAudioTrackID: Int32?
        let avAudioFormat: CMFormatDescription?
        let videoCodec: String
        let videoBitRate: Int64
        let videoDynamicRange: DynamicRange?
        let hasMeasuredFrameRate: Bool
        let audioCodec: String
        let audioChannels: Int
        let audioSampleRate: Int
        let audioLayout: String
        let audioTracks: [TrackInfo]
        let subtitleTracks: [TrackInfo]
    }

    private var attachedPlayerID: ObjectIdentifier?
    private var trackCacheGeneration: UInt64 = 0
    private var cachedTrackMetadata: CachedTrackMetadata?
    private var lastEmittedSnapshot: PlayerSnapshot?

    private func invalidateTrackCache() {
        trackCacheGeneration &+= 1
        cachedTrackMetadata = nil
    }

    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        wantsLayer = true
        layer?.backgroundColor = NSColor.black.cgColor
        layer?.masksToBounds = true
        videoHostView.wantsLayer = true
        videoHostView.layer?.backgroundColor = NSColor.black.cgColor
        videoHostView.layer?.masksToBounds = true
        videoHostView.reapplyTransform = { [weak self] in self?.applyVideoLayerTransform() }
        addSubview(videoHostView)
    }

    override func viewDidMoveToWindow() {
        super.viewDidMoveToWindow()
        layoutVideoHost()
        playerLayer?.setPlaybackWindow(window)
        if let win = window {
            win.backgroundColor = .black
            win.titlebarAppearsTransparent = true
            win.titleVisibility = .hidden
            applyChromeVisibility(to: win, hidden: chromeHidden, animated: false)
        }
    }

    override func viewDidChangeBackingProperties() {
        super.viewDidChangeBackingProperties()
        layoutVideoHost()
    }

    override func viewWillMove(toWindow newWindow: NSWindow?) {
        if let picker = airPlayPicker, window !== newWindow {
            picker.player = nil
            picker.removeFromSuperview()
        }
        if newWindow == nil, let win = window {
            pipPanel?.close()
            applyChromeVisibility(to: win, hidden: false, animated: false)
        }
        super.viewWillMove(toWindow: newWindow)
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    deinit {
        // The run loop retains the timer; stop it when the Go side drops the
        // object without calling close.
        runOnMainThread { [pollTimer, abLoopTimer, embeddedSubtitles] in
            pollTimer?.invalidate()
            abLoopTimer?.invalidate()
            embeddedSubtitles.clear()
        }
    }

    // Never intercept pointer events so Go Liquid Glass overlays, double-click,
    // right-click context menu, and scroll gestures work seamlessly on top.
    override func hitTest(_ point: NSPoint) -> NSView? {
        nil
    }

    override func layout() {
        super.layout()
        layoutVideoHost()
    }

    // MARK: - Player Protocol

    func `open`(req: OpenRequest) throws {
        guard !closed else { throw NativeError.closed }
        let resolvedURL = try Self.mediaURL(req.url)

        teardownLayer(resetState: false)

        currentRequest = req
        desiredVolume = clampedVolume(req.volume)
        desiredMuted = req.muted
        desiredRate = clampedRate(req.rate)
        desiredPlaying = req.autoPlay
        aspectMode = req.aspectMode
        audioDelayMs = req.audioDelayMs
        qualityEnhance = req.qualityEnhance
        frameInterp = req.frameInterp
        videoRotateDeg = normalizedRotation(req.videoRotateDeg)
        videoFlipH = req.videoFlipH
        videoFlipV = req.videoFlipV
        videoZoom = clampedZoom(req.videoZoom)
        videoBrightness = clampedPercent(req.videoBrightness)
        videoContrast = clampedPercent(req.videoContrast)
        videoSaturation = clampedPercent(req.videoSaturation)
        loopFileEnabled = req.loopFile
        if req.abLoopA.isFinite, req.abLoopB.isFinite, req.abLoopA >= 0, req.abLoopB > req.abLoopA {
            abLoopA = req.abLoopA
            abLoopB = req.abLoopB
        } else {
            abLoopA = -1
            abLoopB = -1
        }
        updateVolumeBoostSupport()
        lastError = ""
        lastHTTPStatus = 0
        currentPosition = 0
        currentDuration = 0
        bufferingProgress = 0
        observedBitrateEMA = 0
        stateString = "loading"

        let options = buildOptions(req: req, url: resolvedURL)
        currentOptions = options

        let layer = KSPlayerLayer(url: resolvedURL, isAutoPlay: req.autoPlay, options: options, delegate: self)
        layer.managesDisplaySleep = false
        playerLayer = layer
        layer.setPlaybackWindow(window)
        bindAirPlayPickerPlayer()
        attachCurrentPlayerView()
        applyPlaybackSettings()
        applyVideoFilters()
        updateABLoopTimer()
        emitSnapshot()
    }

    func play() {
        guard !closed, let layer = playerLayer else { return }
        desiredPlaying = true
        startPolling()
        layer.play()
        applyPlaybackSettings()
        emitSnapshot()
    }

    func pause() {
        guard !closed, let layer = playerLayer else { return }
        desiredPlaying = false
        stateString = "paused"
        layer.pause()
        updateABLoopTimer()
        emitSnapshot()
    }

    func stop() {
        teardownLayer(resetState: true)
        emitSnapshot()
    }

    func seek(posSec: Double) {
        guard !closed, posSec.isFinite, let layer = playerLayer else { return }
        embeddedSubtitles.clear()
        let target = max(0, posSec)
        // A seek issued while the engine sits in "ready" (a resume or restart
        // requested before the first frame) must keep playing. Reading only the
        // transient state auto-paused playback in exactly that window.
        let shouldAutoPlay = desiredPlaying || stateString == "playing" || stateString == "buffering"
        let seek = UUID()
        pollingSeek = seek
        startPolling()
        layer.seek(time: target, autoPlay: shouldAutoPlay) { [weak self, weak layer] _ in
            DispatchQueue.main.async {
                guard let self, let layer, self.playerLayer === layer, self.pollingSeek == seek else { return }
                self.pollingSeek = nil
                self.updateEmbeddedSubtitles(at: layer.player.currentPlaybackTime)
                self.emitSnapshot()
            }
        }
    }

    func setVolume(v: Double) {
        desiredVolume = clampedVolume(v)
        applyVolume()
    }

    func setMuted(m: Bool) {
        desiredMuted = m
        if let player = playerLayer?.player {
            player.isMuted = desiredMuted
        }
    }

    func setRate(r: Double) {
        desiredRate = clampedRate(r)
        if let player = playerLayer?.player {
            player.playbackRate = Float(desiredRate)
        }
    }

    func setAspectMode(mode: Int) {
        aspectMode = mode
        layoutVideoHost()
    }

    func setAudioDelayMs(ms: Int) {
        audioDelayMs = ms
        currentOptions?.videoDelay = -Double(ms) / 1000.0
    }

    func selectAudioTrack(trackID: Int) {
        // Tracks are read straight off the engine's own track list, which
        // MEPlayerItem mutates on its FFmpeg open thread and which holds
        // AVStream pointers that are freed when the item is torn down.
        // Enumerating before readyToPlay can therefore race that mutation or
        // dereference a freed AVStream*, so wait for the engine to settle.
        guard !closed, let player = playerLayer?.player, player.isReadyToPlay else { return }
        let tracks = player.tracks(mediaType: .audio)
        if let target = tracks.first(where: { Int($0.trackID) == trackID }) {
            player.select(track: target)
            invalidateTrackCache()
            emitSnapshot()
        }
    }

    func selectSubtitleTrack(trackID: Int) {
        if trackID < 0 {
            selectedEmbeddedTrack = nil
            embeddedSubtitles.clear()
        }
        guard !closed, let player = playerLayer?.player, player.isReadyToPlay else { return }
        let tracks = player.tracks(mediaType: .subtitle)
        if trackID < 0 {
            for t in tracks {
                t.isEnabled = false
            }
            invalidateTrackCache()
            emitSnapshot()
            return
        }
        if let target = tracks.first(where: { Int($0.trackID) == trackID }) {
            let wasEnabled = target.isEnabled
            player.select(track: target)
            if let me = player as? KSMEPlayer, let info = target as? any SubtitleInfo {
                if selectedEmbeddedTrack !== info {
                    embeddedSubtitles.clear()
                    selectedEmbeddedTrack = info
                }
                // Disabled streams were discarded during read-ahead. Refill
                // from the playhead so selecting a buffered VOD has cues.
                if !wasEnabled, me.seekable, currentOptions?.isLiveStream == false,
                   me.playbackState != .seeking {
                    seek(posSec: me.currentPlaybackTime)
                } else {
                    updateEmbeddedSubtitles(at: me.currentPlaybackTime)
                }
            }
            invalidateTrackCache()
            emitSnapshot()
        }
    }

    private func updateEmbeddedSubtitles(at time: TimeInterval) {
        guard let track = selectedEmbeddedTrack else {
            if !embeddedSubtitles.isHidden { embeddedSubtitles.clear() }
            return
        }
        guard let me = playerLayer?.player as? KSMEPlayer, me.isReadyToPlay,
              me.playbackState != .seeking, me.playbackState != .finished,
              track.isEnabled, time.isFinite else {
            embeddedSubtitles.clear()
            return
        }
        embeddedSubtitles.update(track: track, time: time)
    }

    func setQualityEnhance(enabled: Bool) {
        qualityEnhance = enabled
        applyVideoFilters()
    }

    func setFrameInterp(enabled: Bool) {
        frameInterp = enabled
    }

    func setVideoTransform(rotateDeg: Int, flipH: Bool, flipV: Bool, zoom: Double) {
        videoRotateDeg = normalizedRotation(rotateDeg)
        videoFlipH = flipH
        videoFlipV = flipV
        videoZoom = clampedZoom(zoom)
        layoutVideoHost()
    }

    func setVideoColor(brightness: Int, contrast: Int, saturation: Int) {
        videoBrightness = clampedPercent(brightness)
        videoContrast = clampedPercent(contrast)
        videoSaturation = clampedPercent(saturation)
        applyVideoFilters()
    }

    func setLoopFile(enabled: Bool) {
        loopFileEnabled = enabled
        guard let options = currentOptions, let player = playerLayer?.player else { return }
        options.isLoopPlay = enabled
        // The AVPlayer looper is created when the item is installed. A live
        // enable relies on moviePlayDidEnd seeking back to zero; a live disable
        // must stop an existing looper or it would keep repeating.
        (player as? KSAVPlayer)?.setLoopPlay(enabled)
    }

    func setABLoop(aSec: Double, bSec: Double) {
        if aSec.isFinite, bSec.isFinite, aSec >= 0, bSec > aSec {
            abLoopA = aSec
            abLoopB = bSec
        } else {
            abLoopA = -1
            abLoopB = -1
        }
        updateABLoopTimer()
    }

    func togglePictureInPicture() throws {
        guard !closed, let layer = playerLayer else {
            throw ApplePlayerBridgeError.pipUnavailable
        }
        if let pipPanel {
            pipPanel.dismiss(restore: true)
            return
        }
        if let player = layer.player as? KSMEPlayer {
            try startPanelPiP(player: player)
            emitSnapshot()
            return
        }
        guard let pip = layer.player.pipController else {
            throw ApplePlayerBridgeError.pipUnavailable
        }
        if layer.isPipActive {
            layer.isPipActive = false
        } else if pip.isPictureInPictureActive {
            pip.stopPictureInPicture()
        } else {
            guard pip.isPictureInPicturePossible else {
                throw ApplePlayerBridgeError.pipUnavailable
            }
            layer.isPipActive = true
        }
        emitSnapshot()
    }

    private func panelPiPVideoSize(for player: KSMEPlayer) -> CGSize? {
        guard player.isReadyToPlay, let view = player.videoOutput, view.superview === videoHostView,
              view.pixelBuffer != nil, window?.screen != nil else { return nil }
        let size = player.naturalSize
        guard size.width.isFinite, size.height.isFinite, size.width > 0, size.height > 0 else { return nil }
        return size
    }

    private func startPanelPiP(player: KSMEPlayer) throws {
        guard let size = panelPiPVideoSize(for: player), let view = player.videoOutput, let screen = window?.screen else {
            throw ApplePlayerBridgeError.pipUnavailable
        }
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        player.contentMode = .scaleAspectFill
        let panel = PictureInPicturePanel(videoView: view, subtitleView: embeddedSubtitles, videoSize: size, screen: screen) { [weak self] in
            guard let self, let layer = self.playerLayer else { return }
            // Route through play()/pause() so `desiredPlaying` follows what the
            // user asked for from the PiP window too, not just the main HUD.
            if layer.player.isPlaying {
                self.pause()
            } else {
                self.play()
            }
        } onDismiss: { [weak self] restore in
            self?.finishPanelPiP(restore: restore)
        }
        pipPanel = panel
        panel.updatePlayback(isPlaying: player.isPlaying)
        panel.orderFrontRegardless()
        CATransaction.commit()
    }

    private func finishPanelPiP(restore: Bool) {
        guard let panel = pipPanel else { return }
        pipPanel = nil
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        embeddedSubtitles.removeFromSuperview()
        panel.videoView.removeFromSuperview()
        if !closed, playerLayer?.player.view === panel.videoView {
            attachCurrentPlayerView()
            // A paused renderer keeps its last frame. Fit that frame to the
            // inline viewport before AppKit shows the restored window.
            panel.videoView.layoutSubtreeIfNeeded()
        }
        CATransaction.commit()
        if restore, let window {
            if window.isMiniaturized {
                window.deminiaturize(nil)
            }
            if #available(macOS 14.0, *) {
                NSApp.activate()
            } else {
                NSApp.activate(ignoringOtherApps: true)
            }
            window.makeKeyAndOrderFront(nil)
        }
        emitSnapshot()
    }

    func showAirPlayPicker(win: NativeWindow, rect: CGRect) {
        guard !closed, let contentView = win.contentView else { return }
        let picker: AVRoutePickerView
        if let existing = airPlayPicker {
            picker = existing
        } else {
            let created = PassThroughRoutePickerView(frame: .zero)
            created.isRoutePickerButtonBordered = false
            created.alphaValue = 0.01
            airPlayPicker = created
            picker = created
        }
        // Without an owning player the picker cannot route anything: KSPlayer
        // paints through AVSampleBufferDisplayLayer for its FFmpeg engine, so
        // only the full AVPlayer engine can hand AirPlay video a real
        // AVQueuePlayer. Rebind on every show because the engine may have
        // fallen back since the picker was created.
        bindAirPlayPickerPlayer()
        if picker.superview !== contentView {
            picker.removeFromSuperview()
            contentView.addSubview(picker)
        }
        let anchorRect = CGRect(
            x: rect.origin.x,
            y: rect.origin.y,
            width: max(24, rect.size.width),
            height: max(24, rect.size.height)
        )
        picker.frame = anchorRect
        picker.layoutSubtreeIfNeeded()
        if let button = findButton(in: picker) {
            button.performClick(nil)
        }
    }

    /// bindAirPlayPickerPlayer points the route picker at the current engine's
    /// AVQueuePlayer so the cast button can actually route the AVPlayer stream.
    private func bindAirPlayPickerPlayer() {
        guard let picker = airPlayPicker else { return }
        // AVRoutePickerView.player is a *strong* reference: leaving a stale
        // player bound would keep a torn-down AVQueuePlayer (and its decoder,
        // network and its 64-packet buffer) alive for the app's lifetime.
        picker.player = (playerLayer?.player as? KSAVPlayer)?.player
    }

    func setChromeHidden(hidden: Bool) {
        guard !closed else { return }
        guard chromeHidden != hidden else { return }
        chromeHidden = hidden
        if let win = window {
            applyChromeVisibility(to: win, hidden: hidden, animated: true)
        }
        // The MyGo canvas owns the idle cursor. A window exit may trigger
        // this fade while the pointer is already over another window.
    }

    private func applyChromeVisibility(to win: NSWindow, hidden: Bool, animated: Bool) {
        let buttons: [NSWindow.ButtonType] = [.closeButton, .miniaturizeButton, .zoomButton]
        // isHidden as well as alpha: an alpha-0 traffic light is still hit
        // tested, so a hidden-HUD click near the top-left corner could close or
        // minimize the player window by accident.
        let setHidden: (Bool) -> Void = { flag in
            for kind in buttons {
                win.standardWindowButton(kind)?.isHidden = flag
            }
        }
        let setAlpha: (CGFloat) -> Void = { value in
            for kind in buttons {
                win.standardWindowButton(kind)?.alphaValue = value
            }
        }

        chromeGeneration += 1
        let generation = chromeGeneration

        guard animated else {
            setAlpha(hidden ? 0 : 1)
            setHidden(hidden)
            return
        }

        if hidden {
            NSAnimationContext.runAnimationGroup { ctx in
                ctx.duration = 0.18
                for kind in buttons {
                    win.standardWindowButton(kind)?.animator().alphaValue = 0
                }
            } completionHandler: { [weak self] in
                MainActor.assumeIsolated {
                    // A fade-in started meanwhile bumped the generation; its
                    // completion owns the final state.
                    guard let self, self.chromeGeneration == generation else { return }
                    setHidden(true)
                }
            }
        } else {
            // Show first, then fade in: a still-hidden button would swallow the
            // first clicks while invisible, and its fade would not be seen.
            setHidden(false)
            setAlpha(0)
            NSAnimationContext.runAnimationGroup { ctx in
                ctx.duration = 0.18
                for kind in buttons {
                    win.standardWindowButton(kind)?.animator().alphaValue = 1
                }
            } completionHandler: { [weak self] in
                MainActor.assumeIsolated {
                    guard let self, self.chromeGeneration == generation else { return }
                    setAlpha(1)
                }
            }
        }
    }

    func captureScreenshot(outputPath: String) async throws {
        guard !closed else { throw NativeError.closed }
        let trimmedPath = outputPath.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedPath.isEmpty else {
            throw NSError(
                domain: "Appleplayer",
                code: 1,
                userInfo: [NSLocalizedDescriptionKey: "empty screenshot output path"]
            )
        }
        guard let layer = playerLayer else {
            throw NSError(
                domain: "Appleplayer",
                code: 2,
                userInfo: [NSLocalizedDescriptionKey: "player is not ready"]
            )
        }
        let player = layer.player
        guard player.isReadyToPlay else {
            throw NSError(
                domain: "Appleplayer",
                code: 2,
                userInfo: [NSLocalizedDescriptionKey: "video frame is not ready"]
            )
        }
        try Task.checkCancellation()
        guard let cgImage = await player.thumbnailImageAtCurrentTime() else {
            throw NSError(
                domain: "Appleplayer",
                code: 3,
                userInfo: [NSLocalizedDescriptionKey: "no decoded video frame available"]
            )
        }
        try Task.checkCancellation()
        let writer = Task.detached(priority: .userInitiated) {
            try ApplePlayerView.writeScreenshotPNG(cgImage: cgImage, to: trimmedPath, createParent: false)
        }
        try await withTaskCancellationHandler {
            try await writer.value
        } onCancel: {
            writer.cancel()
        }
    }

    nonisolated static func writeScreenshotPNG(cgImage: CGImage, to outputPath: String, createParent: Bool = true) throws {
        try Task.checkCancellation()
        let trimmed = outputPath.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            throw NSError(
                domain: "Appleplayer",
                code: 1,
                userInfo: [NSLocalizedDescriptionKey: "empty screenshot output path"]
            )
        }
        let destURL = URL(fileURLWithPath: trimmed)
        let parentURL = destURL.deletingLastPathComponent()
        let fm = FileManager.default
        if createParent {
            try fm.createDirectory(at: parentURL, withIntermediateDirectories: true)
        }

        let stage = parentURL.appendingPathComponent(".kankan-shot-\(UUID().uuidString)", isDirectory: true)
        try fm.createDirectory(at: stage, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        defer { try? fm.removeItem(at: stage) }
        let tmpURL = stage.appendingPathComponent("frame.png")
        guard let dest = CGImageDestinationCreateWithURL(
            tmpURL as CFURL,
            UTType.png.identifier as CFString,
            1,
            nil
        ) else {
            throw NSError(
                domain: "Appleplayer",
                code: 4,
                userInfo: [NSLocalizedDescriptionKey: "failed to create PNG image destination"]
            )
        }
        CGImageDestinationAddImage(dest, cgImage, nil)
        guard CGImageDestinationFinalize(dest) else {
            throw NSError(
                domain: "Appleplayer",
                code: 5,
                userInfo: [NSLocalizedDescriptionKey: "failed to finalize PNG image"]
            )
        }
        let attrs = try fm.attributesOfItem(atPath: tmpURL.path)
        let fileSize = (attrs[.size] as? NSNumber)?.int64Value ?? 0
        guard fileSize > 8 else {
            throw NSError(
                domain: "Appleplayer",
                code: 6,
                userInfo: [NSLocalizedDescriptionKey: "screenshot PNG file is empty"]
            )
        }
        try Task.checkCancellation()
        try fm.linkItem(at: tmpURL, to: destURL)
    }

    func snapshot() -> PlayerSnapshot {
        buildSnapshot()
    }

    func onUpdate(fn: @escaping @Sendable (PlayerSnapshot) -> Void) -> any Closer {
        let id = nextListenerID
        nextListenerID += 1
        listeners[id] = fn
        return NativeCloser { [weak self] in
            if Thread.isMainThread {
                MainActor.assumeIsolated { _ = self?.listeners.removeValue(forKey: id) }
            } else {
                DispatchQueue.main.sync { _ = self?.listeners.removeValue(forKey: id) }
            }
        }
    }

    nonisolated func close() throws {
        if Thread.isMainThread {
            MainActor.assumeIsolated { closeOnMainThread() }
        } else {
            DispatchQueue.main.sync { closeOnMainThread() }
        }
    }

    private func closeOnMainThread() {
        closed = true
        if let win = window {
            applyChromeVisibility(to: win, hidden: false, animated: false)
        }
        chromeHidden = false
        listeners.removeAll()
        pipActiveCancellable?.cancel()
        pipActiveCancellable = nil
        airPlayPicker?.player = nil
        airPlayPicker?.removeFromSuperview()
        airPlayPicker = nil
        teardownLayer(resetState: true)
    }

    // MARK: - Helpers

    private static let streamingSchemes: Set<String> = [
        "http", "https", "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp",
        "srt", "mms", "mmsh", "mmst",
    ]

    private static func mediaURL(_ input: String) throws -> URL {
        let trimmed = input.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { throw ApplePlayerBridgeError.invalidURL }
        let hasScheme = trimmed.range(of: #"^[a-zA-Z][a-zA-Z0-9+.-]*:"#, options: .regularExpression) != nil
        if !hasScheme, !trimmed.contains("://") {
            return URL(fileURLWithPath: trimmed)
        }
        guard let url = URL(string: trimmed), let scheme = url.scheme?.lowercased() else {
            throw ApplePlayerBridgeError.invalidURL
        }
        if scheme == "file" {
            let host = url.host?.lowercased() ?? ""
            guard (host.isEmpty || host == "localhost"), url.path.hasPrefix("/") else {
                throw ApplePlayerBridgeError.invalidURL
            }
        } else {
            guard streamingSchemes.contains(scheme), trimmed.dropFirst(scheme.count).hasPrefix("://") else {
                throw ApplePlayerBridgeError.invalidURL
            }
        }
        return url
    }

    private func buildOptions(req: OpenRequest, url: URL) -> KSOptions {
        let options = ApplePlaybackOptions(preferredDPI: req.preferredDPI)
        options.automaticWindowResize = false
        options.registerRemoteControll = false
        options.hardwareDecode = req.hardwareDecode
        options.isSecondOpen = req.secondOpen
        if req.secondOpen, !url.isFileURL {
            // 38+ Mbps 4K HEVC live streams carry ~5 MB/s and 1.5-2.5 s GOPs.
            // FFmpeg's avformat_find_stream_info exits early as soon as SPS/PPS
            // and audio parameters are parsed (typically 0.4-1.5 s), so giving
            // a 16 MB / 3.0 s ceiling avoids mid-GOP 0x0 / 0 fps fallback while
            // keeping fast streams snappy. Leave AVFMT_FLAG_NOBUFFER off so
            // probed packets immediately seed the decoder buffer.
            options.probesize = 16_000_000
            options.maxAnalyzeDuration = 3_000_000
            options.nobuffer = false
            options.formatContextOptions["scan_all_pmts"] = 0
        }
        options.autoDeInterlace = req.autoDeinterlace
        // yadif mode 1 emits one frame per field (double rate); mode 0 keeps
        // the source frame rate. Honor the user's 反交错 2x setting instead of
        // always using the library default.
        options.deinterlaceMode = req.deinterlaceDoubleRate ? 1 : 0
        options.forceAVSync = req.forceAVSync
        // Go owns track selection, including disabling native captions for translation.
        options.autoSelectEmbedSubtitle = false
        options.videoDelay = -Double(req.audioDelayMs) / 1000.0
        options.startPlayRate = Float(desiredRate)
        options.isLoopPlay = req.loopFile
        options.canStartPictureInPictureAutomaticallyFromInline = false

        let minBuf = req.miniBufferSec > 0 ? req.miniBufferSec : 0.8
        options.preferredForwardBufferDuration = max(0.2, min(minBuf, 30.0))
        // Keep KSPlayer's 30 s default max buffer ceiling (resume watermark at 15 s)
        // so 10-second live HLS segments never starve the decoder between fetches.
        options.maxBufferDuration = max(options.preferredForwardBufferDuration * 6.0, 30.0)

        let headers = KSHTTPHeaderSanitizer.playbackHeaders(req.headers, userAgent: req.userAgent, referer: req.referer)
        if let userAgent = headers["User-Agent"] {
            options.userAgent = userAgent
        }
        options.referer = headers["Referer"]
        options.appendHeader(headers)
        // Fast, resilient live-stream FFmpeg demuxer & network options.
        // Give live HTTP/HLS segment reads at least 15 s of rw_timeout headroom
        // so slow multi-hop 302 redirects and 10 s CDN segments do not spuriously
        // abort with ETIMEDOUT; retry transient 5xx CDN hiccups while preserving
        // fast-fail on permanent 404/403/401 responses.
        let scheme = url.scheme?.lowercased() ?? ""
        let timeoutSec = req.timeoutSec > 0 ? req.timeoutSec : 10
        let httpReadTimeoutSec = max(timeoutSec, 15)
        let httpTimeoutUS = min(Int64(httpReadTimeoutSec), Int64.max / 1_000_000) * 1_000_000
        let rtspTimeoutUS = min(Int64(timeoutSec), Int64.max / 1_000_000) * 1_000_000
        if scheme == "http" || scheme == "https" {
            options.formatContextOptions["reconnect"] = 1
            options.formatContextOptions["reconnect_streamed"] = 1
            options.formatContextOptions["reconnect_on_network_error"] = 1
            options.formatContextOptions["reconnect_on_http_error"] = "5xx"
            options.formatContextOptions["reconnect_delay_max"] = 2
            options.formatContextOptions["rw_timeout"] = httpTimeoutUS
            // A 2 MB TCP receive buffer gives ~420 ms of kernel headroom at
            // 38 Mbps 4K so LAN udpxy / multicast relays do not stall on TCP
            // backpressure during brief Wi-Fi jitter.
            options.formatContextOptions["recv_buffer_size"] = 2_097_152
        } else if scheme == "rtsp" || scheme == "rtsps" {
            if req.rtspOverTCP {
                options.formatContextOptions["rtsp_transport"] = "tcp"
            }
            // FFmpeg 6+ uses "timeout" for RTSP. Keep stimeout for older demuxers.
            options.formatContextOptions["stimeout"] = rtspTimeoutUS
            options.formatContextOptions["timeout"] = rtspTimeoutUS
        }

        switch req.engine.lowercased() {
        case "auto2":
            options.firstPlayerTypeOverride = KSAVPlayer.self
            options.secondPlayerTypeOverride = KSMEPlayer.self
            options.disableFallbackPlayer = false
        case "ksplayer":
            options.firstPlayerTypeOverride = KSMEPlayer.self
            options.secondPlayerTypeOverride = nil
            options.disableFallbackPlayer = true
        case "avplayer":
            options.firstPlayerTypeOverride = KSAVPlayer.self
            options.secondPlayerTypeOverride = nil
            options.disableFallbackPlayer = true
        default: // "auto1"
            options.firstPlayerTypeOverride = KSMEPlayer.self
            options.secondPlayerTypeOverride = KSAVPlayer.self
            options.disableFallbackPlayer = false
        }

        return options
    }

    // MARK: - Error description

    /// describePlaybackError flattens a playback error, its underlying-error
    /// chain and the engine's HTTP error log into one message Go can classify,
    /// plus the HTTP status when one is known.
    ///
    /// AVFoundation hides the failing status of a 4xx stream in
    /// AVPlayerItem.errorLog(), and KSPlayer's FFmpeg errors keep the real
    /// cause ("Server returned 404 Not Found") in the NSUnderlyingErrorKey
    /// AVError message. Using `localizedDescription` alone used to leave just
    /// "avformat can't open input", so Go's PermanentPlaybackFailure could not
    /// recognize a 404/403/401 and kept spawning fallbacks that could only
    /// fail too.
    private func describePlaybackError(_ error: Error, player: MediaPlayerProtocol) -> (message: String, httpStatus: Int) {
        var parts: [String] = []
        let item = (player as? KSAVPlayer)?.player.currentItem
        let httpStatus = PlaybackHTTPError.statusCode(for: error, item: item)

        func append(_ text: String?) {
            guard let text else { return }
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty, !parts.contains(trimmed) {
                parts.append(trimmed)
            }
        }

        // The AVPlayerItem error log carries the real HTTP status and the
        // server's own comment for AVPlayer failures.
        append(item?.errorLog()?.events.last?.errorComment)

        var current: NSError? = error as NSError
        var depth = 0
        while let ns = current, depth < 6 {
            append(ns.localizedDescription)
            append(ns.localizedFailureReason)
            if let underlying = ns.userInfo[NSUnderlyingErrorKey] {
                if let avError = underlying as? KSPlayer.AVError {
                    append(avError.message)
                } else if let underlyingError = underlying as? Error {
                    let underlyingNS = underlyingError as NSError
                    append(underlyingNS.localizedDescription)
                    append(underlyingNS.localizedFailureReason)
                }
            }
            current = ns.userInfo[NSUnderlyingErrorKey] as? NSError
            depth += 1
        }

        if httpStatus > 0 {
            // "HTTP error 404" is the marker Go's PermanentPlaybackFailure
            // matches, so a detected status always reaches the classifier.
            append("HTTP error \(httpStatus)")
        }
        let message = parts.isEmpty ? (error as NSError).localizedDescription : parts.joined(separator: " / ")
        return (message, httpStatus)
    }

    private func attachCurrentPlayerView() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        defer { CATransaction.commit() }
        embeddedSubtitles.removeFromSuperview()
        for sub in videoHostView.subviews {
            sub.removeFromSuperview()
        }
        observePipState()
        guard let player = playerLayer?.player else {
            attachedPlayerID = nil
            return
        }
        attachedPlayerID = ObjectIdentifier(player as AnyObject)
        guard let view = player.view else { return }
        // Autoresizing mask avoids running the AutoLayout constraint solver on
        // every pixel of live macOS window resize (60-120 Hz).
        view.translatesAutoresizingMaskIntoConstraints = true
        view.autoresizingMask = [.width, .height]
        view.frame = videoHostView.bounds
        videoHostView.addSubview(view)
        if player is KSMEPlayer {
            embeddedSubtitles.translatesAutoresizingMaskIntoConstraints = true
            addSubview(embeddedSubtitles, positioned: .above, relativeTo: videoHostView)
        }
        layoutVideoHost()
    }

    /// AVKit completes a PiP start or stop asynchronously. Observe its window
    /// state to refresh display sleep prevention and report the completed transition.
    private func observePipState() {
        pipActiveCancellable?.cancel()
        pipActiveCancellable = nil
        guard let controller = (playerLayer?.player as? KSAVPlayer)?.pipController else { return }
        pipActiveCancellable = controller.publisher(for: \.isPictureInPictureActive, options: [.new])
            .removeDuplicates()
            .receive(on: DispatchQueue.main)
            .sink { [weak self, weak controller] _ in
                MainActor.assumeIsolated {
                    guard let self, let controller, let layer = self.playerLayer,
                          layer.player.pipController === controller else { return }
                    layer.updateDisplaySleepAssertion()
                    self.emitSnapshot()
                }
            }
    }

    private func applyPlaybackSettings() {
        guard let player = playerLayer?.player else { return }
        applyVolume()
        player.isMuted = desiredMuted
        player.playbackRate = Float(desiredRate)
        // AirPlay video is only possible through the full AVPlayer engine:
        // KSPlayer paints with AVSampleBufferDisplayLayer, whose
        // allowsExternalPlayback is false. Enabling it here (AVQueuePlayer
        // defaults it on, but an explicit value survives engine fallbacks)
        // makes the cast button actually route an AVPlayer stream.
        if player is KSAVPlayer {
            player.allowsExternalPlayback = true
            player.usesExternalPlaybackWhileExternalScreenIsActive = true
        }
        applyAspectMode()
        layoutVideoHost()
    }

    /// applyVolume splits the requested level into hardware volume (0...1) and
    /// software gain (1...2). KSPlayer's audio outputs implement the gain in
    /// their PCM path; a progressive AVPlayer uses an MTAudioProcessingTap.
    /// AVPlayer HLS cannot amplify and stays at 100%.
    private func applyVolume() {
        guard let player = playerLayer?.player else { return }
        updateVolumeBoostSupport()
        let hardware = Float(min(1.0, desiredVolume))
        let gain = Float(max(1.0, desiredVolume))
        if let me = player as? KSMEPlayer {
            player.playbackVolume = hardware
            me.setSoftwareGain(gain)
        } else if let av = player as? KSAVPlayer {
            player.playbackVolume = hardware
            av.softwareGain = isHLSStream ? 1.0 : gain
            if av.onSoftwareGainReady == nil {
                av.onSoftwareGainReady = { [weak self, weak av] in
                    guard let self, let av, (self.playerLayer?.player as? KSAVPlayer) === av else { return }
                    self.emitSnapshot()
                }
            }
        } else {
            player.playbackVolume = hardware
        }
    }

    /// updateVolumeBoostSupport records whether the active engine can reach
    /// 200% right now. KSPlayer always can; AVPlayer only for non-HLS media
    /// whose MTAudioProcessingTap was installed.
    private func updateVolumeBoostSupport() {
        guard let player = playerLayer?.player else {
            volumeBoostSupported = false
            return
        }
        if player is KSMEPlayer {
            volumeBoostSupported = true
        } else if let av = player as? KSAVPlayer {
            volumeBoostSupported = av.supportsSoftwareGain && !isHLSStream
        } else {
            volumeBoostSupported = false
        }
    }

    /// isHLSStream classifies the current request as Apple HLS. AVPlayer
    /// bypasses MTAudioProcessingTap on HLS, so 200% must degrade to 100%.
    private var isHLSStream: Bool {
        if currentOptions?.formatName == "hls" { return true }
        guard let raw = currentRequest?.url else { return false }
        let ext = URL(string: raw)?.pathExtension.lowercased() ?? ""
        return ext == "m3u8" || ext == "m3u"
    }

    private func applyAspectMode() {
        guard let player = playerLayer?.player else { return }
        let desiredMode: UIViewContentMode
        if pipPanel != nil {
            desiredMode = .scaleAspectFill
        } else {
            switch aspectMode {
            case 2: // cover / fill
                desiredMode = .scaleAspectFill
            case 1, 3: // 16:9 or 4:3 forced frame box
                desiredMode = .scaleToFill
            default: // 0 = auto / contain; absorb tiny <=2% H.264 macroblock padding (e.g. 960x544 / 1920x1088)
                let b = videoHostView.bounds
                // naturalSize is backed by AVStream fields that MEPlayerItem is
                // still filling in on its open thread until readyToPlay: reading
                // it early races that write and can yield garbage or infinity.
                // Contain is the correct pre-ready mode anyway.
                let ns = player.isReadyToPlay ? player.naturalSize : .zero
                if b.width > 0, b.height > 0, ns.width.isFinite, ns.height.isFinite, ns.width > 0, ns.height > 0 {
                    let viewRatio = b.width / b.height
                    let videoRatio = ns.width / ns.height
                    let diff = abs(viewRatio - videoRatio) / max(viewRatio, videoRatio)
                    desiredMode = (diff <= 0.025) ? .scaleAspectFill : .scaleAspectFit
                } else {
                    desiredMode = .scaleAspectFit
                }
            }
        }
        if player.contentMode != desiredMode {
            player.contentMode = desiredMode
        }
    }

    private func layoutVideoHost() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        defer { CATransaction.commit() }
        let b = bounds
        let targetFrame: CGRect
        if b.width > 0, b.height > 0 {
            let targetAspect: CGFloat?
            switch aspectMode {
            case 1:
                targetAspect = 16.0 / 9.0
            case 3:
                targetAspect = 4.0 / 3.0
            default:
                targetAspect = nil
            }
            if let ratio = targetAspect {
                var w = b.width
                var h = w / ratio
                if h > b.height {
                    h = b.height
                    w = h * ratio
                }
                targetFrame = CGRect(
                    x: (b.width - w) * 0.5,
                    y: (b.height - h) * 0.5,
                    width: w,
                    height: h
                )
            } else {
                targetFrame = b
            }
        } else {
            targetFrame = b
        }
        if embeddedSubtitles.superview === self, embeddedSubtitles.frame != targetFrame {
            embeddedSubtitles.frame = targetFrame
        }
        // A 90°/270° layer rotates its own frame, so swap the host's width and
        // height: the unrotated host is portrait and the rotated picture fills
        // the same landscape box without clipping. The parent clips the
        // overhang while the layer transform animates.
        var hostFrame = targetFrame
        if videoRotateDeg == 90 || videoRotateDeg == 270, targetFrame.width > 0, targetFrame.height > 0 {
            let cx = targetFrame.midX
            let cy = targetFrame.midY
            let w = targetFrame.height
            let h = targetFrame.width
            hostFrame = CGRect(x: cx - w * 0.5, y: cy - h * 0.5, width: w, height: h)
        }
        if videoHostView.frame != hostFrame {
            videoHostView.frame = hostFrame
        }
        if let view = playerLayer?.player.view, view.superview === videoHostView, view.frame != videoHostView.bounds {
            view.frame = videoHostView.bounds
        }
        applyVideoLayerTransform()
        applyAspectMode()
    }

    /// applyVideoLayerTransform composes the zoom/flip scale and the quarter
    /// rotation around the layer's center anchor. `embeddedSubtitles` is a
    /// sibling of `videoHostView`, so captions stay upright and untransformed.
    private func applyVideoLayerTransform() {
        videoHostView.wantsLayer = true
        guard let layer = videoHostView.layer else { return }
        let sx = CGFloat(videoZoom * (videoFlipH ? -1 : 1))
        let sy = CGFloat(videoZoom * (videoFlipV ? -1 : 1))
        let transform = centeredVideoTransform(
            bounds: videoHostView.bounds, anchor: layer.anchorPoint,
            degrees: videoRotateDeg, scaleX: sx, scaleY: sy
        )
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        layer.transform = transform
        CATransaction.commit()
    }

    /// applyVideoFilters composes every Core Image effect the player supports:
    /// the optional sharpen pass, and a single CIColorControls that carries both
    /// the quality-enhancement baseline and the user's equalizer. When nothing
    /// is active it clears contentFilters so a neutral stream pays no CI/HDR
    /// conversion cost at all.
    private func applyVideoFilters() {
        videoHostView.wantsLayer = true
        // NSView.contentFilters is the AppKit-sanctioned way to run Core Image
        // over a layer-backed view and its subviews; assigning layer.filters
        // alone needs layerUsesCoreImageFilters and silently does nothing
        // otherwise.
        let colorActive = videoBrightness != 0 || videoContrast != 0 || videoSaturation != 0
        guard qualityEnhance || colorActive else {
            videoHostView.contentFilters = []
            return
        }
        var filters: [CIFilter] = []
        if qualityEnhance, let sharpen = CIFilter(name: "CISharpenLuminance") {
            sharpen.setValue(0.45, forKey: kCIInputSharpnessKey)
            filters.append(sharpen)
        }
        if let color = CIFilter(name: "CIColorControls") {
            let values = videoColorFilterValues(
                brightness: videoBrightness, contrast: videoContrast,
                saturation: videoSaturation, enhanced: qualityEnhance
            )
            color.setValue(values.brightness, forKey: kCIInputBrightnessKey)
            color.setValue(values.contrast, forKey: kCIInputContrastKey)
            color.setValue(values.saturation, forKey: kCIInputSaturationKey)
            filters.append(color)
        }
        videoHostView.contentFilters = filters
    }

    // MARK: - A-B loop

    /// updateABLoopTimer keeps the 50 ms A-B poll armed only while a valid
    /// range exists and the engine is actually playing.
    private func updateABLoopTimer() {
        guard abLoopB > abLoopA, abLoopA >= 0, stateString == "playing", playerLayer != nil else {
            abLoopTimer?.invalidate()
            abLoopTimer = nil
            return
        }
        guard abLoopTimer == nil else { return }
        let timer = Timer(timeInterval: 0.05, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated {
                guard let self else { return }
                self.stepABLoop(
                    position: self.playerLayer?.player.currentPlaybackTime ?? .nan,
                    now: CACurrentMediaTime(),
                    seekTo: self.seek
                )
            }
        }
        RunLoop.main.add(timer, forMode: .common)
        abLoopTimer = timer
    }

    func stepABLoop(position: Double, now: TimeInterval, seekTo: (Double) -> Void) {
        guard abLoopB > abLoopA, abLoopA >= 0, stateString == "playing", playerLayer != nil else {
            updateABLoopTimer()
            return
        }
        guard position.isFinite, position >= abLoopB else { return }
        // A seek takes a moment to land; re-seeking every 50 ms would flood the
        // engine, so the position is only pulled back once per 300 ms.
        guard now - abLoopLastSeekAt >= 0.3 else { return }
        abLoopLastSeekAt = now
        seekTo(abLoopA)
    }

    private func startPolling() {
        guard pollTimer == nil else { return }
        let timer = Timer(timeInterval: 0.25, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated {
                self?.emitSnapshot(fromTimer: true)
            }
        }
        RunLoop.main.add(timer, forMode: .common)
        pollTimer = timer
    }

    private func stopPolling() {
        pollTimer?.invalidate()
        pollTimer = nil
    }

    private func updatePolling() {
        guard !closed, let layer = playerLayer else {
            stopPolling()
            return
        }
        // AutoPlay=false leaves the layer initialized until play or prepare.
        let preparing = stateString == "loading" && layer.state != .initialized
        let running = stateString == "playing" || stateString == "buffering"
        let settlingReadySeek = stateString == "ready" && layer.player.playbackState == .seeking
        if preparing || running || desiredPlaying || pollingSeek != nil || settlingReadySeek {
            startPolling()
        } else {
            stopPolling()
        }
    }

    private func teardownLayer(resetState: Bool) {
        selectedEmbeddedTrack = nil
        embeddedSubtitles.clear()
        embeddedSubtitles.removeFromSuperview()
        desiredPlaying = false
        pollingSeek = nil
        stopPolling()
        abLoopTimer?.invalidate()
        abLoopTimer = nil
        abLoopA = -1
        abLoopB = -1
        abLoopLastSeekAt = 0
        volumeBoostSupported = false
        pipActiveCancellable?.cancel()
        pipActiveCancellable = nil
        airPlayPicker?.player = nil
        // Detach the panel before closing it: its dismiss callback would
        // otherwise run finishPanelPiP and emit a stale snapshot for the layer
        // that is being torn down.
        if let panel = pipPanel {
            pipPanel = nil
            panel.videoView.removeFromSuperview()
            panel.close()
        }
        if let layer = playerLayer {
            layer.delegate = nil
            layer.player.delegate = nil
            // FFmpeg interrupts the old input and closes it on its demux queue.
            // Keep the view and playback controls on the main thread.
            layer.stop()
            layer.player.view?.removeFromSuperview()
        }
        playerLayer = nil
        currentOptions = nil
        attachedPlayerID = nil
        invalidateTrackCache()
        lastEmittedSnapshot = nil
        for sub in videoHostView.subviews {
            sub.removeFromSuperview()
        }
        if resetState {
            stateString = "idle"
            lastError = ""
            lastHTTPStatus = 0
            currentPosition = 0
            currentDuration = 0
            bufferingProgress = 0
        }
    }

    private func buildSnapshot() -> PlayerSnapshot {
        guard let layer = playerLayer else {
            return PlayerSnapshot(
                state: stateString,
                activeEngine: "",
                error: lastError,
                positionSec: 0,
                durationSec: 0,
                bufferingProgress: 0,
                width: 0,
                height: 0,
                fps: 0,
                bitrateBps: 0,
                bytesRead: 0,
                droppedFrames: 0,
                videoCodec: "",
                audioCodec: "",
                audioChannels: 0,
                audioSampleRate: 0,
                audioLayout: "",
                hardwareDecode: currentRequest?.hardwareDecode ?? true,
                piPActive: false,
                piPSupported: false,
                audioTracks: [],
                subtitleTracks: [],
                dynamicRange: "",
                httpStatus: lastHTTPStatus,
                volumeBoostSupported: false
            )
        }

        let player = layer.player
        let playerID = ObjectIdentifier(player as AnyObject)
        let isAV = player is KSAVPlayer
        let engineName = isAV ? "avplayer" : "ksplayer"

        // The FFmpeg-backed MEPlayerItem mutates its track list on its own open
        // thread; enumerating tracks from the 4Hz snapshot poll while it does can
        // race that mutation. Only read tracks once the player is ready to play.
        let readyToPlay = player.isReadyToPlay
        let mePlayer = player as? KSMEPlayer
        let avPlayer = player as? KSAVPlayer
        let activeVideo: (any MediaPlayerTrack)?
        if !readyToPlay {
            activeVideo = nil
        } else if let mePlayer {
            activeVideo = mePlayer.activeVideoTrack()
        } else if let avPlayer {
            activeVideo = avPlayer.activeVideoTrack()
        } else {
            let videoTracks = player.tracks(mediaType: .video)
            activeVideo = videoTracks.first(where: { $0.isEnabled }) ?? videoTracks.first
        }
        let nominal = Double(activeVideo?.nominalFrameRate ?? 0)
        let pixelBuffer = readyToPlay ? mePlayer?.videoOutput?.pixelBuffer : nil
        let info = readyToPlay ? player.dynamicInfo : nil

        let reportedPosition = player.currentPlaybackTime
        let pos = reportedPosition.isFinite ? max(0, reportedPosition) : currentPosition
        // duration/naturalSize are only meaningful once the engine has parsed
        // the stream: before that MEPlayerItem reads them off AVStream fields it
        // is still filling in on its open thread, and a live HLS rendition can
        // report infinity. Keep the last known values until readyToPlay.
        let dur: Double
        let natural: CGSize
        if readyToPlay {
            let reportedDuration = player.duration
            dur = reportedDuration.isFinite ? max(0, reportedDuration) : currentDuration
            let size = player.naturalSize
            natural = size.width.isFinite && size.height.isFinite ? size : .zero
        } else {
            dur = currentDuration
            natural = .zero
        }
        var width = safeRoundedInt(natural.width)
        var height = safeRoundedInt(natural.height)
        // The FFmpeg engine fixes naturalSize when the stream opens; prefer the
        // dimensions of the frame on screen so mid-stream resolution changes
        // (adaptive HLS, live re-encodes) reach Go.
        if let pb = pixelBuffer, pb.width > 0, pb.height > 0 {
            var liveWidth = Double(pb.width)
            let sar = pb.aspectRatio
            if sar.width > 0, sar.height > 0, sar.width != sar.height {
                liveWidth = liveWidth * Double(sar.width) / Double(sar.height)
            }
            // The FFmpeg transpose filter has already rotated the displayed frame.
            width = safeRoundedInt(liveWidth)
            height = pb.height
        }
        var fps = nominal
        var fpsMeasured = false
        var bitrateBps: Int64 = 0
        var bytesRead: Int64 = 0
        var droppedFrames = 0
        var videoCodec = ""
        var audioCodec = ""
        var audioChannels = 0
        var audioSampleRate = 0
        var audioLayout = ""
        var dynamicRange = ""
        var mappedAudioTracks: [TrackInfo] = []
        var mappedSubtitleTracks: [TrackInfo] = []

        if let info {
            bytesRead = info.bytesRead
            // The FFmpeg-backed engine measures video and audio separately.
            // Only report a sum once the video track has measured something:
            // an audio-only 192K would hide the static video rate from the
            // fallback below.
            let measuredVideo = Int64(max(0, info.videoBitrate))
            if measuredVideo > 0 {
                bitrateBps = addTelemetryCount(measuredVideo, Int64(info.audioBitrate))
            }
            let measuredFPS = info.displayFPS
            // Accept a measured display rate only inside a plausible band
            // around the container's declared rate: stale pre-pause counts and
            // post-seek glitches used to report absurd values. An unknown
            // declared rate keeps the measurement out, so Go can keep the
            // ffprobe rate instead of a guess.
            if measuredFPS >= max(1.0, nominal * 0.5), measuredFPS <= nominal * 2.0 + 1.0 {
                fps = measuredFPS
                fpsMeasured = true
            } else if nominal > 0 {
                fps = nominal
            }
            droppedFrames = Int(info.droppedVideoFrameCount)
        } else if let item = avPlayer?.player.currentItem, let events = item.accessLog()?.events, let logEvent = events.last {
            if item !== accessLogItem || completedEvents >= events.count {
                accessLogItem = item
                completedEvents = 0
                completedBytes = 0
                completedDrops = 0
            }
            while completedEvents < events.count - 1 {
                let event = events[completedEvents]
                completedBytes = addTelemetryCount(completedBytes, event.numberOfBytesTransferred)
                completedDrops = addTelemetryCount(completedDrops, event.numberOfDroppedVideoFrames)
                completedEvents += 1
            }
            bytesRead = addTelemetryCount(completedBytes, logEvent.numberOfBytesTransferred)
            droppedFrames = addTelemetryCount(completedDrops, logEvent.numberOfDroppedVideoFrames)
            // indicatedBitrate is the encoder's own number for the rendition
            // the player picked; observedBitrate is a noisy short-term
            // average, so it is only an EMA-smoothed fallback when AVFoundation
            // has not indicated anything yet (e.g. right after opening).
            // Both can be `Double.infinity` (unbounded peak bitrate / a stalled
            // segment counter), which would trap `Int64(_:)` and, worse, latch
            // the EMA to infinity so every later snapshot traps too.
            let indicated = logEvent.indicatedBitrate
            let observed = logEvent.observedBitrate
            if indicated.isFinite, indicated > 0 {
                bitrateBps = safeInt64(indicated)
            } else if observed.isFinite, observed > 0 {
                let smoothed = observedBitrateEMA.isFinite && observedBitrateEMA > 0
                    ? observedBitrateEMA * 0.7 + observed * 0.3
                    : observed
                observedBitrateEMA = smoothed.isFinite ? smoothed : 0
                bitrateBps = safeInt64(observedBitrateEMA)
            }
        }

        if readyToPlay {
            let avAudioTracks = avPlayer?.tracks(mediaType: .audio)
            let activeAVAudio = avAudioTracks?.first(where: \.isEnabled)
            let activeAVAudioFormat = activeAVAudio?.formatDescription
            let meta: CachedTrackMetadata
            if let existing = cachedTrackMetadata, existing.playerID == playerID,
               existing.generation == trackCacheGeneration, existing.videoTrackID == activeVideo?.trackID,
               existing.avAudioTrackID == activeAVAudio?.trackID, existing.avAudioFormat == activeAVAudioFormat
            {
                meta = existing
            } else {
                var resolvedVideoCodec = ""
                var resolvedVideoBitRate: Int64 = 0
                var resolvedVideoDynamicRange: DynamicRange?
                var resolvedHasMeasuredFrameRate = true
                if let activeVideo {
                    if let ff = activeVideo as? FFmpegAssetTrack {
                        resolvedVideoCodec = ff.codecName
                        resolvedHasMeasuredFrameRate = ff.hasMeasuredFrameRate
                    } else {
                        resolvedVideoCodec = fourCCToCodecName(activeVideo.codecType)
                    }
                    resolvedVideoBitRate = activeVideo.bitRate
                    resolvedVideoDynamicRange = activeVideo.dynamicRange
                }

                var resolvedAudioCodec = ""
                var resolvedAudioChannels = 0
                var resolvedAudioSampleRate = 0
                var resolvedAudioLayout = ""
                let rawAudioTracks = avAudioTracks ?? player.tracks(mediaType: .audio)
                let builtAudioTracks: [TrackInfo] = rawAudioTracks.map { track in
                    var codec = ""
                    var ch = 0
                    var sr = 0
                    var layout = ""
                    if let ff = track as? FFmpegAssetTrack {
                        codec = ff.codecName
                        if let desc = ff.audioDescriptor {
                            sr = Int(desc.sampleRate)
                            // On macOS the output layout is always collapsed to
                            // stereo, so `audioFormat.channelCount` reported 2ch
                            // for every stream. Prefer the container's own count.
                            let sourceChannels = ff.sourceChannelCount
                            ch = sourceChannels > 0 ? sourceChannels : Int(desc.audioFormat.channelCount)
                            layout = channelLayoutLabel(channels: ch)
                        }
                    } else {
                        codec = fourCCToCodecName(track.codecType)
                        if let asbd = track.audioStreamBasicDescription {
                            sr = safeRoundedInt(asbd.mSampleRate)
                            ch = Int(asbd.mChannelsPerFrame)
                            layout = channelLayoutLabel(channels: ch)
                        }
                    }
                    if track.isEnabled || resolvedAudioCodec.isEmpty {
                        resolvedAudioCodec = codec
                        if ch > 0 { resolvedAudioChannels = ch }
                        if sr > 0 { resolvedAudioSampleRate = sr }
                        if !layout.isEmpty { resolvedAudioLayout = layout }
                    }
                    let displayName = track.name.isEmpty ? (track.language ?? track.languageCode ?? codec) : track.name
                    return TrackInfo(
                        id: Int(track.trackID),
                        name: displayName,
                        language: track.languageCode ?? "",
                        codec: codec,
                        channels: ch,
                        sampleRate: sr,
                        channelLayout: layout,
                        selected: track.isEnabled
                    )
                }

                let rawSubtitleTracks = player.tracks(mediaType: .subtitle)
                let builtSubtitleTracks: [TrackInfo] = rawSubtitleTracks.map { track in
                    let codec: String
                    if let ff = track as? FFmpegAssetTrack {
                        codec = ff.codecName
                    } else {
                        codec = fourCCToCodecName(track.codecType)
                    }
                    let displayName = track.name.isEmpty ? (track.language ?? track.languageCode ?? "Subtitle \(track.trackID)") : track.name
                    return TrackInfo(
                        id: Int(track.trackID),
                        name: displayName,
                        language: track.languageCode ?? "",
                        codec: codec,
                        channels: 0,
                        sampleRate: 0,
                        channelLayout: "",
                        selected: track.isEnabled
                    )
                }

                meta = CachedTrackMetadata(
                    playerID: playerID,
                    generation: trackCacheGeneration,
                    videoTrackID: activeVideo?.trackID,
                    avAudioTrackID: activeAVAudio?.trackID,
                    avAudioFormat: activeAVAudioFormat,
                    videoCodec: resolvedVideoCodec,
                    videoBitRate: resolvedVideoBitRate,
                    videoDynamicRange: resolvedVideoDynamicRange,
                    hasMeasuredFrameRate: resolvedHasMeasuredFrameRate,
                    audioCodec: resolvedAudioCodec,
                    audioChannels: resolvedAudioChannels,
                    audioSampleRate: resolvedAudioSampleRate,
                    audioLayout: resolvedAudioLayout,
                    audioTracks: builtAudioTracks,
                    subtitleTracks: builtSubtitleTracks
                )
                cachedTrackMetadata = meta
            }

            if let activeVideo {
                videoCodec = meta.videoCodec
                if width <= 0 || height <= 0 {
                    let s = activeVideo.naturalSize
                    width = safeRoundedInt(s.width)
                    height = safeRoundedInt(s.height)
                }
                if (width <= 0 || height <= 0),
                   let pb = pixelBuffer,
                   pb.width > 0, pb.height > 0
                {
                    width = pb.width
                    height = pb.height
                }
                if fps <= 0 && activeVideo.nominalFrameRate > 0 {
                    fps = Double(activeVideo.nominalFrameRate)
                }
                if !fpsMeasured, !meta.hasMeasuredFrameRate {
                    // When joining a live MPEG-TS stream mid-GOP, avformat may not
                    // have an avg_frame_rate yet; prefer KSPlayer's live measured
                    // displayFPS once frames are rendering, otherwise report 0 so
                    // Go does not display the fabricated 24 fps pacing guess.
                    if let measured = info?.displayFPS, measured >= 1.0, measured <= 240.0 {
                        fps = measured
                    } else {
                        fps = 0
                    }
                }
                if bitrateBps <= 0 && meta.videoBitRate > 0 {
                    bitrateBps = meta.videoBitRate
                }
                var range = meta.videoDynamicRange
                // HDR Vivid can first appear in decoded frame side data.
                if range != .dolbyVision,
                   let transfer = pixelBuffer?.transferFunction
                {
                    if transfer == kCVImageBufferTransferFunction_ITU_R_2100_HLG {
                        range = .hlg
                    } else if transfer == kCVImageBufferTransferFunction_SMPTE_ST_2084_PQ {
                        range = .hdr10
                    }
                }
                dynamicRange = range?.description ?? ""
            }

            audioCodec = meta.audioCodec
            audioChannels = meta.audioChannels
            audioSampleRate = meta.audioSampleRate
            audioLayout = meta.audioLayout
            mappedAudioTracks = meta.audioTracks
            mappedSubtitleTracks = meta.subtitleTracks
        }

        let pipSupported: Bool
        let pipActive: Bool
        if let player = player as? KSMEPlayer {
            pipActive = pipPanel?.isVisible == true
            pipSupported = pipActive || panelPiPVideoSize(for: player) != nil
        } else {
            let controller = player.pipController
            pipActive = controller?.isPictureInPictureActive ?? false
            pipSupported = pipActive || controller?.isPictureInPicturePossible == true
        }
        updateVolumeBoostSupport()

        return PlayerSnapshot(
            state: stateString,
            activeEngine: engineName,
            error: lastError,
            positionSec: pos,
            durationSec: dur,
            bufferingProgress: bufferingProgress,
            width: max(0, width),
            height: max(0, height),
            fps: max(0, fps),
            bitrateBps: max(0, bitrateBps),
            bytesRead: max(0, bytesRead),
            droppedFrames: max(0, droppedFrames),
            videoCodec: videoCodec,
            audioCodec: audioCodec,
            audioChannels: audioChannels,
            audioSampleRate: audioSampleRate,
            audioLayout: audioLayout,
            hardwareDecode: isAV || (readyToPlay && mePlayer?.isHardwareDecoding == true),
            piPActive: pipActive,
            piPSupported: pipSupported,
            audioTracks: mappedAudioTracks,
            subtitleTracks: mappedSubtitleTracks,
            dynamicRange: dynamicRange,
            httpStatus: lastHTTPStatus,
            volumeBoostSupported: volumeBoostSupported
        )
    }

    private func emitSnapshot(fromTimer: Bool = false) {
        updatePolling()
        guard !closed, !listeners.isEmpty else { return }
        let snap = buildSnapshot()
        switch snap.state {
        case "ready", "paused", "ended", "failed":
            if snap == lastEmittedSnapshot { return }
        case "idle":
            if fromTimer, snap == lastEmittedSnapshot { return }
        default:
            break
        }
        lastEmittedSnapshot = snap
        // A callback can cancel another subscription while delivering this snapshot.
        for id in listeners.keys {
            listeners[id]?(snap)
        }
    }

    private func findButton(in view: NSView) -> NSButton? {
        if let btn = view as? NSButton {
            return btn
        }
        for sub in view.subviews {
            if let found = findButton(in: sub) {
                return found
            }
        }
        return nil
    }

    private func fourCCToCodecName(_ code: FourCharCode) -> String {
        switch code {
        case kCMVideoCodecType_H264:
            return "h264"
        case kCMVideoCodecType_HEVC, kCMVideoCodecType_HEVCWithAlpha:
            return "hevc"
        case kCMVideoCodecType_AV1:
            return "av1"
        case kCMVideoCodecType_VP9:
            return "vp9"
        case kAudioFormatMPEG4AAC:
            return "aac"
        case kAudioFormatAC3:
            return "ac3"
        case kAudioFormatEnhancedAC3:
            return "eac3"
        case kAudioFormatOpus:
            return "opus"
        case kAudioFormatFLAC:
            return "flac"
        case kAudioFormatMPEGLayer3:
            return "mp3"
        default:
            let chars: [UInt8] = [
                UInt8((code >> 24) & 0xFF),
                UInt8((code >> 16) & 0xFF),
                UInt8((code >> 8) & 0xFF),
                UInt8(code & 0xFF),
            ]
            if chars.allSatisfy({ $0 >= 32 && $0 < 127 }) {
                return String(bytes: chars, encoding: .ascii)?.trimmingCharacters(in: .whitespaces) ?? ""
            }
            return ""
        }
    }

    private func channelLayoutLabel(channels: Int) -> String {
        switch channels {
        case 1: return "mono"
        case 2: return "stereo"
        case 6: return "5.1"
        case 8: return "7.1"
        default: return channels > 0 ? "\(channels)ch" : ""
        }
    }
}

private final class ApplePlaybackOptions: KSOptions {
    private let prefersLowBitRate: Bool?

    init(preferredDPI: String) {
        switch preferredDPI.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() {
        case "流畅优先", "low":
            prefersLowBitRate = true
        case "高清优先", "high":
            prefersLowBitRate = false
        default:
            prefersLowBitRate = nil
        }
        super.init()
        if let prefersLowBitRate {
            videoAdaptable = false
            // AVPlayer uses zero for an unrestricted peak rate.
            preferredPeakBitRate = prefersLowBitRate ? 1_000_000 : 0
        }
    }

    override func videoFrameMaxCount(fps: Float, naturalSize: CGSize, isLive: Bool) -> UInt8 {
        isLive ? 12 : super.videoFrameMaxCount(fps: fps, naturalSize: naturalSize, isLive: isLive)
    }

    override func wantedVideo(tracks: [MediaPlayerTrack]) -> Int? {
        guard let prefersLowBitRate, formatName == "hls" else { return nil }
        let variants = tracks.indices.filter { tracks[$0].bitRate > 0 }
        return variants.min { lhs, rhs in
            prefersLowBitRate ? tracks[lhs].bitRate < tracks[rhs].bitRate : tracks[lhs].bitRate > tracks[rhs].bitRate
        }
    }
}

extension ApplePlayerView: KSPlayerLayerDelegate {
    func player(layer: KSPlayerLayer, state: KSPlayerState) {
        guard layer === playerLayer else { return }
        if let pipPanel, pipPanel.videoView !== layer.player.view {
            pipPanel.close()
        }
        // If KSPlayerLayer fell back to secondPlayerType, re-apply settings & view wiring.
        let currentPlayerID = ObjectIdentifier(layer.player as AnyObject)
        if attachedPlayerID != currentPlayerID {
            selectedEmbeddedTrack = nil
            embeddedSubtitles.clear()
            invalidateTrackCache()
            // The route picker retains the previous AVQueuePlayer until rebound.
            bindAirPlayPickerPlayer()
            if pipPanel == nil {
                attachCurrentPlayerView()
            } else {
                attachedPlayerID = currentPlayerID
                observePipState()
            }
            applyPlaybackSettings()
        } else if pipPanel == nil, let view = layer.player.view, view.superview !== videoHostView {
            attachCurrentPlayerView()
            applyPlaybackSettings()
            bindAirPlayPickerPlayer()
        }
        pipPanel?.updatePlayback(isPlaying: layer.player.isPlaying)
        switch state {
        case .initialized:
            stateString = "idle"
        case .preparing:
            stateString = "loading"
        case .readyToPlay:
            stateString = "ready"
            invalidateTrackCache()
            applyPlaybackSettings()
            // The layer applies a seek deferred during loading after this
            // delegate call returns. Catch it even if ready parked the timer.
            DispatchQueue.main.async { [weak self, weak layer] in
                guard let self, let layer, self.playerLayer === layer, self.stateString == "ready" else { return }
                self.emitSnapshot()
            }
        case .buffering:
            stateString = "buffering"
            desiredPlaying = true
            bufferingProgress = Double(layer.bufferingProgress)
        case .bufferFinished:
            stateString = "playing"
            // The engine is running again: keep the intent in sync even when
            // playback was resumed by AVKit's own PiP controls rather than by
            // our play().
            desiredPlaying = true
            bufferingProgress = 100
        case .paused:
            stateString = "paused"
            desiredPlaying = false
        case .playedToTheEnd:
            embeddedSubtitles.clear()
            stateString = "ended"
            desiredPlaying = false
        case .error:
            embeddedSubtitles.clear()
            // player(layer:finish:) owns the failure snapshot: it carries the
            // described error and HTTP status. Emitting here would publish
            // "failed" with an empty error first.
            stateString = "failed"
            return
        }
        updateABLoopTimer()
        emitSnapshot()
    }

    func player(layer: KSPlayerLayer, currentTime: TimeInterval, totalTime: TimeInterval) {
        guard layer === playerLayer else { return }
        updateEmbeddedSubtitles(at: currentTime)
        if currentTime.isFinite { currentPosition = max(0, currentTime) }
        if totalTime.isFinite { currentDuration = max(0, totalTime) }
        bufferingProgress = Double(layer.bufferingProgress)
    }

    func player(layer: KSPlayerLayer, finish error: Error?) {
        guard layer === playerLayer else { return }
        desiredPlaying = false
        abLoopTimer?.invalidate()
        abLoopTimer = nil
        if let error {
            let described = describePlaybackError(error, player: layer.player)
            lastError = described.message
            lastHTTPStatus = described.httpStatus
            stateString = "failed"
        } else {
            stateString = "ended"
        }
        emitSnapshot()
    }

    func player(layer: KSPlayerLayer, bufferedCount: Int, consumeTime: TimeInterval) {
        guard layer === playerLayer else { return }
        bufferingProgress = Double(layer.bufferingProgress)
        emitSnapshot()
    }
}
