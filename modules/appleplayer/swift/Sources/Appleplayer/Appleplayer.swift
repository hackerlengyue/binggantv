import AppKit
import AVFoundation
import AVKit
import CoreImage
import CoreMedia
import Foundation
import KSPlayer

@MainActor
public func makePlayer() -> any Player {
    KSOptions.logLevel = .warning
    KSOptions.isPipPopViewController = false
    KSOptions.useSystemHTTPProxy = false
    return ApplePlayerView()
}

private enum ApplePlayerBridgeError: LocalizedError {
    case invalidURL(String)
    case pipUnavailable

    var errorDescription: String? {
        switch self {
        case .invalidURL(let raw):
            return "invalid media URL: \(raw)"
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

@MainActor
final class ApplePlayerView: NSView, Player {
    private let videoHostView = NSView(frame: .zero)
    private var playerLayer: KSPlayerLayer?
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
    private var aspectMode: Int = 0
    private var audioDelayMs: Int = 0
    private var qualityEnhance: Bool = false
    private var frameInterp: Bool = false

    private var pollTimer: Timer?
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
    private var airPlayPicker: AVRoutePickerView?
    private var pipPanel: PictureInPicturePanel?

    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        wantsLayer = true
        layer?.backgroundColor = NSColor.black.cgColor
        layer?.masksToBounds = true
        videoHostView.wantsLayer = true
        videoHostView.layer?.backgroundColor = NSColor.black.cgColor
        videoHostView.layer?.masksToBounds = true
        addSubview(videoHostView)
    }

    override func viewDidMoveToWindow() {
        super.viewDidMoveToWindow()
        if let win = window {
            win.backgroundColor = .black
            win.titlebarAppearsTransparent = true
            win.titleVisibility = .hidden
            applyChromeVisibility(to: win, hidden: chromeHidden, animated: false)
        }
    }

    override func viewWillMove(toWindow newWindow: NSWindow?) {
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
        pollTimer?.invalidate()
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
        let trimmed = req.url.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            throw ApplePlayerBridgeError.invalidURL(req.url)
        }
        let resolvedURL: URL
        if trimmed.contains("://"), let parsed = URL(string: trimmed) {
            resolvedURL = parsed
        } else if trimmed.hasPrefix("/") {
            resolvedURL = URL(fileURLWithPath: trimmed)
        } else if let parsed = URL(string: trimmed) {
            resolvedURL = parsed
        } else {
            throw ApplePlayerBridgeError.invalidURL(req.url)
        }

        teardownLayer(resetState: false)

        currentRequest = req
        desiredVolume = max(0, min(1, req.volume))
        desiredMuted = req.muted
        desiredRate = req.rate > 0 ? req.rate : 1.0
        aspectMode = req.aspectMode
        audioDelayMs = req.audioDelayMs
        qualityEnhance = req.qualityEnhance
        frameInterp = req.frameInterp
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
        playerLayer = layer
        attachCurrentPlayerView()
        applyPlaybackSettings()
        applyQualityEnhance()
        startPolling()
        emitSnapshot()
    }

    func play() {
        guard !closed, let layer = playerLayer else { return }
        layer.play()
        applyPlaybackSettings()
        if stateString == "paused" || stateString == "ready" || stateString == "idle" {
            stateString = "playing"
        }
        emitSnapshot()
    }

    func pause() {
        guard !closed, let layer = playerLayer else { return }
        layer.pause()
        stateString = "paused"
        emitSnapshot()
    }

    func stop() {
        teardownLayer(resetState: true)
        emitSnapshot()
    }

    func seek(posSec: Double) {
        guard !closed, let layer = playerLayer else { return }
        let target = max(0, posSec)
        let shouldAutoPlay = (stateString == "playing" || stateString == "buffering")
        layer.seek(time: target, autoPlay: shouldAutoPlay) { [weak self] _ in
            DispatchQueue.main.async {
                self?.emitSnapshot()
            }
        }
    }

    func setVolume(v: Double) {
        desiredVolume = max(0, min(1, v))
        if let player = playerLayer?.player {
            player.playbackVolume = Float(desiredVolume)
        }
    }

    func setMuted(m: Bool) {
        desiredMuted = m
        if let player = playerLayer?.player {
            player.isMuted = desiredMuted
        }
    }

    func setRate(r: Double) {
        desiredRate = max(0.25, min(4.0, r))
        if let player = playerLayer?.player {
            player.playbackRate = Float(desiredRate)
        }
    }

    func setAspectMode(mode: Int) {
        aspectMode = mode
        applyAspectMode()
        layoutVideoHost()
    }

    func setAudioDelayMs(ms: Int) {
        audioDelayMs = ms
        currentOptions?.videoDelay = -Double(ms) / 1000.0
    }

    func selectAudioTrack(trackID: Int) {
        guard let player = playerLayer?.player else { return }
        let tracks = player.tracks(mediaType: .audio)
        if let target = tracks.first(where: { Int($0.trackID) == trackID }) {
            player.select(track: target)
            emitSnapshot()
        }
    }

    func selectSubtitleTrack(trackID: Int) {
        guard let player = playerLayer?.player else { return }
        let tracks = player.tracks(mediaType: .subtitle)
        if trackID < 0 {
            for t in tracks {
                t.isEnabled = false
            }
            emitSnapshot()
            return
        }
        if let target = tracks.first(where: { Int($0.trackID) == trackID }) {
            player.select(track: target)
            emitSnapshot()
        }
    }

    func setQualityEnhance(enabled: Bool) {
        qualityEnhance = enabled
        applyQualityEnhance()
    }

    func setFrameInterp(enabled: Bool) {
        frameInterp = enabled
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
        let panel = PictureInPicturePanel(videoView: view, videoSize: size, screen: screen) { [weak self] in
            guard let self, let layer = self.playerLayer else { return }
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
        panel.videoView.removeFromSuperview()
        if !closed, playerLayer?.player.view === panel.videoView {
            attachCurrentPlayerView()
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

    func setChromeHidden(hidden: Bool) {
        guard !closed else { return }
        guard chromeHidden != hidden else { return }
        chromeHidden = hidden
        if let win = window {
            applyChromeVisibility(to: win, hidden: hidden, animated: true)
        }
        if hidden {
            NSCursor.setHiddenUntilMouseMoves(true)
        }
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

    func snapshot() -> PlayerSnapshot {
        buildSnapshot()
    }

    func onUpdate(fn: @escaping @Sendable (PlayerSnapshot) -> Void) -> any Closer {
        let id = nextListenerID
        nextListenerID += 1
        listeners[id] = fn
        return NativeCloser { [weak self] in
            DispatchQueue.main.async {
                self?.listeners.removeValue(forKey: id)
            }
        }
    }

    func close() throws {
        closed = true
        if let win = window {
            applyChromeVisibility(to: win, hidden: false, animated: false)
        }
        chromeHidden = false
        listeners.removeAll()
        airPlayPicker?.removeFromSuperview()
        airPlayPicker = nil
        teardownLayer(resetState: true)
    }

    // MARK: - Helpers

    private func buildOptions(req: OpenRequest, url: URL) -> KSOptions {
        let options = KSOptions()
        options.automaticWindowResize = false
        options.registerRemoteControll = false
        options.hardwareDecode = req.hardwareDecode
        options.isSecondOpen = req.secondOpen
        options.autoDeInterlace = req.autoDeinterlace
        // yadif mode 1 emits one frame per field (double rate); mode 0 keeps
        // the source frame rate. Honor the user's 反交错 2x setting instead of
        // always using the library default.
        KSOptions.yadifMode = req.deinterlaceDoubleRate ? 1 : 0
        // Subtitles are rendered by the app's own Go overlay: do not let
        // KSPlayer auto-pick an embedded subtitle or decode every text track.
        options.autoSelectEmbedSubtitle = false
        options.videoDelay = -Double(req.audioDelayMs) / 1000.0
        options.startPlayRate = Float(req.rate > 0 ? req.rate : 1.0)
        options.canStartPictureInPictureAutomaticallyFromInline = false

        let minBuf = req.miniBufferSec > 0 ? req.miniBufferSec : 0.8
        options.preferredForwardBufferDuration = max(0.2, min(minBuf, 10.0))
        options.maxBufferDuration = max(options.preferredForwardBufferDuration * 4.0, 8.0)

        let ua = req.userAgent.trimmingCharacters(in: .whitespacesAndNewlines)
        if !ua.isEmpty {
            options.userAgent = ua
        }
        let referer = req.referer.trimmingCharacters(in: .whitespacesAndNewlines)
        if !referer.isEmpty {
            options.referer = referer
        }
        var extraHeaders = req.headers
        if !ua.isEmpty && extraHeaders["User-Agent"] == nil {
            extraHeaders["User-Agent"] = ua
        }
        if !referer.isEmpty && extraHeaders["Referer"] == nil {
            extraHeaders["Referer"] = referer
        }
        if !extraHeaders.isEmpty {
            options.appendHeader(extraHeaders)
        }

        // Fast, resilient live-stream FFmpeg demuxer & network options.
        let scheme = url.scheme?.lowercased() ?? ""
        if scheme == "http" || scheme == "https" {
            options.formatContextOptions["reconnect"] = 1
            options.formatContextOptions["reconnect_streamed"] = 1
            options.formatContextOptions["reconnect_on_network_error"] = 1
            options.formatContextOptions["reconnect_delay_max"] = 2
            options.formatContextOptions["rw_timeout"] = 10_000_000
        } else if scheme == "rtsp" || scheme == "rtsps" {
            if req.rtspOverTCP {
                options.formatContextOptions["rtsp_transport"] = "tcp"
            }
            options.formatContextOptions["stimeout"] = 10_000_000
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
        var httpStatus = 0

        func append(_ text: String?) {
            guard let text else { return }
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty, !parts.contains(trimmed) {
                parts.append(trimmed)
            }
        }

        // The AVPlayerItem error log carries the real HTTP status and the
        // server's own comment for AVPlayer failures.
        if let avPlayer = player as? KSAVPlayer,
           let events = avPlayer.player.currentItem?.errorLog()?.events,
           let last = events.last
        {
            if last.errorStatusCode > 0 {
                httpStatus = Int(last.errorStatusCode)
            }
            append(last.errorComment)
        }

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

        if httpStatus == 0 {
            httpStatus = Self.httpStatus(in: parts.joined(separator: " "))
        }
        if httpStatus > 0 {
            // "HTTP error 404" is the marker Go's PermanentPlaybackFailure
            // matches, so a detected status always reaches the classifier.
            append("HTTP error \(httpStatus)")
        }
        let message = parts.isEmpty ? (error as NSError).localizedDescription : parts.joined(separator: " / ")
        return (message, httpStatus)
    }

    /// httpStatus(in:) extracts an HTTP status from engine error text using the
    /// phrasings FFmpeg and AVFoundation use ("Server returned 404 Not Found",
    /// "HTTP error 403", "status=410").
    private static func httpStatus(in text: String) -> Int {
        let lower = text.lowercased()
        for marker in ["http error ", "server returned ", "status=", "status: ", "status "] {
            var searchRange = lower.startIndex ..< lower.endIndex
            while let range = lower.range(of: marker, range: searchRange) {
                let digits = lower[range.upperBound...].prefix(3)
                if digits.count == 3, let code = Int(digits), (400 ... 599).contains(code) {
                    return code
                }
                searchRange = range.upperBound ..< lower.endIndex
            }
        }
        return 0
    }

    private func attachCurrentPlayerView() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        defer { CATransaction.commit() }
        for sub in videoHostView.subviews {
            sub.removeFromSuperview()
        }
        guard let view = playerLayer?.player.view else { return }
        view.translatesAutoresizingMaskIntoConstraints = false
        view.frame = videoHostView.bounds
        videoHostView.addSubview(view)
        NSLayoutConstraint.activate([
            view.topAnchor.constraint(equalTo: videoHostView.topAnchor),
            view.leadingAnchor.constraint(equalTo: videoHostView.leadingAnchor),
            view.bottomAnchor.constraint(equalTo: videoHostView.bottomAnchor),
            view.trailingAnchor.constraint(equalTo: videoHostView.trailingAnchor),
        ])
        applyAspectMode()
        layoutVideoHost()
    }

    private func applyPlaybackSettings() {
        guard let player = playerLayer?.player else { return }
        player.playbackVolume = Float(desiredVolume)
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
    }

    private func applyAspectMode() {
        guard let player = playerLayer?.player else { return }
        if pipPanel != nil {
            player.contentMode = .scaleAspectFill
            return
        }
        switch aspectMode {
        case 2: // cover / fill
            player.contentMode = .scaleAspectFill
        case 1, 3: // 16:9 or 4:3 forced frame box
            player.contentMode = .scaleToFill
        default: // 0 = auto / contain; absorb tiny <=2% H.264 macroblock padding (e.g. 960x544 / 1920x1088)
            let b = videoHostView.bounds
            let ns = player.naturalSize
            if b.width > 0, b.height > 0, ns.width > 0, ns.height > 0 {
                let viewRatio = b.width / b.height
                let videoRatio = ns.width / ns.height
                let diff = abs(viewRatio - videoRatio) / max(viewRatio, videoRatio)
                player.contentMode = (diff <= 0.025) ? .scaleAspectFill : .scaleAspectFit
            } else {
                player.contentMode = .scaleAspectFit
            }
        }
    }

    private func layoutVideoHost() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        defer { CATransaction.commit() }
        let b = bounds
        guard b.width > 0, b.height > 0 else {
            videoHostView.frame = b
            return
        }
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
            videoHostView.frame = CGRect(
                x: (b.width - w) * 0.5,
                y: (b.height - h) * 0.5,
                width: w,
                height: h
            )
        } else {
            videoHostView.frame = b
        }
        videoHostView.needsLayout = true
        videoHostView.layoutSubtreeIfNeeded()
        applyAspectMode()
    }

    private func applyQualityEnhance() {
        videoHostView.wantsLayer = true
        // NSView.contentFilters is the AppKit-sanctioned way to run Core Image
        // over a layer-backed view and its subviews; assigning layer.filters
        // alone needs layerUsesCoreImageFilters and silently does nothing
        // otherwise.
        guard qualityEnhance else {
            videoHostView.contentFilters = []
            return
        }
        var filters: [CIFilter] = []
        if let sharpen = CIFilter(name: "CISharpenLuminance") {
            sharpen.setValue(0.45, forKey: kCIInputSharpnessKey)
            filters.append(sharpen)
        }
        if let color = CIFilter(name: "CIColorControls") {
            color.setValue(1.06, forKey: kCIInputContrastKey)
            color.setValue(1.05, forKey: kCIInputSaturationKey)
            filters.append(color)
        }
        videoHostView.contentFilters = filters
    }

    private func startPolling() {
        pollTimer?.invalidate()
        let timer = Timer(timeInterval: 0.25, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated {
                self?.emitSnapshot()
            }
        }
        RunLoop.main.add(timer, forMode: .common)
        pollTimer = timer
    }

    private func teardownLayer(resetState: Bool) {
        pollTimer?.invalidate()
        pollTimer = nil
        pipPanel?.close()
        if let layer = playerLayer {
            layer.delegate = nil
            layer.stop()
            layer.player.view?.removeFromSuperview()
        }
        playerLayer = nil
        currentOptions = nil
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
                httpStatus: lastHTTPStatus
            )
        }

        let player = layer.player
        let isAV = player is KSAVPlayer
        let engineName = isAV ? "avplayer" : "ksplayer"

        let pos = player.currentPlaybackTime.isFinite ? max(0, player.currentPlaybackTime) : currentPosition
        let dur = player.duration.isFinite ? max(0, player.duration) : currentDuration
        let natural = player.naturalSize
        var width = Int(natural.width.rounded())
        var height = Int(natural.height.rounded())
        var fps = Double(player.nominalFrameRate)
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

        if let info = player.dynamicInfo {
            bytesRead = info.bytesRead
            // The FFmpeg-backed engine measures video and audio separately.
            // Only report a sum once the video track has measured something:
            // an audio-only 192K would hide the static video rate from the
            // fallback below.
            let measuredVideo = Int64(max(0, info.videoBitrate))
            if measuredVideo > 0 {
                bitrateBps = measuredVideo + Int64(max(0, info.audioBitrate))
            }
            let nominal = Double(player.nominalFrameRate)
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
        } else if let avPlayer = player as? KSAVPlayer,
                  let events = avPlayer.player.currentItem?.accessLog()?.events,
                  let logEvent = events.last {
            bytesRead = events.reduce(0) { $0 + max(0, $1.numberOfBytesTransferred) }
            droppedFrames = events.reduce(0) { $0 + max(0, $1.numberOfDroppedVideoFrames) }
            // indicatedBitrate is the encoder's own number for the rendition
            // the player picked; observedBitrate is a noisy short-term
            // average, so it is only an EMA-smoothed fallback when AVFoundation
            // has not indicated anything yet (e.g. right after opening).
            if logEvent.indicatedBitrate > 0 {
                bitrateBps = Int64(logEvent.indicatedBitrate)
            } else if logEvent.observedBitrate > 0 {
                observedBitrateEMA = observedBitrateEMA > 0
                    ? observedBitrateEMA * 0.7 + logEvent.observedBitrate * 0.3
                    : logEvent.observedBitrate
                bitrateBps = Int64(observedBitrateEMA)
            }
        }

        // The FFmpeg-backed MEPlayerItem mutates its track list on its own open
        // thread; enumerating tracks from the 4Hz snapshot poll while it does can
        // race that mutation. Only read tracks once the player is ready to play.
        let readyToPlay = player.isReadyToPlay

        let videoTracks = readyToPlay ? player.tracks(mediaType: .video) : []
        if let activeVideo = videoTracks.first(where: { $0.isEnabled }) ?? videoTracks.first {
            if let ff = activeVideo as? FFmpegAssetTrack {
                videoCodec = ff.codecName
            } else {
                videoCodec = fourCCToCodecName(activeVideo.codecType)
            }
            if width <= 0 || height <= 0 {
                let s = activeVideo.naturalSize
                width = Int(s.width.rounded())
                height = Int(s.height.rounded())
            }
            if fps <= 0 && activeVideo.nominalFrameRate > 0 {
                fps = Double(activeVideo.nominalFrameRate)
            }
            if !fpsMeasured, let ff = activeVideo as? FFmpegAssetTrack, !ff.hasMeasuredFrameRate {
                // The container declared no frame rate (0/0) and KSPlayer paced
                // at a 24 fps guess: report 0 so Go keeps the real ffprobe rate
                // instead of showing the fabricated 24.
                fps = 0
            }
            if bitrateBps <= 0 && activeVideo.bitRate > 0 {
                bitrateBps = activeVideo.bitRate
            }
            if let range = activeVideo.dynamicRange {
                dynamicRange = range.description
            }
        }

        let rawAudioTracks = readyToPlay ? player.tracks(mediaType: .audio) : []
        let mappedAudioTracks: [TrackInfo] = rawAudioTracks.map { track in
            var codec = ""
            var ch = 0
            var sr = 0
            var layout = ""
            if let ff = track as? FFmpegAssetTrack {
                codec = ff.codecName
                if let desc = ff.audioDescriptor {
                    sr = Int(desc.sampleRate)
                    ch = Int(desc.audioFormat.channelCount)
                    layout = channelLayoutLabel(channels: ch)
                }
            } else {
                codec = fourCCToCodecName(track.codecType)
                if let asbd = track.audioStreamBasicDescription {
                    sr = Int(asbd.mSampleRate.rounded())
                    ch = Int(asbd.mChannelsPerFrame)
                    layout = channelLayoutLabel(channels: ch)
                }
            }
            if track.isEnabled || audioCodec.isEmpty {
                audioCodec = codec
                if ch > 0 { audioChannels = ch }
                if sr > 0 { audioSampleRate = sr }
                if !layout.isEmpty { audioLayout = layout }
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

        let rawSubtitleTracks = readyToPlay ? player.tracks(mediaType: .subtitle) : []
        let mappedSubtitleTracks: [TrackInfo] = rawSubtitleTracks.map { track in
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
            hardwareDecode: currentOptions?.hardwareDecode ?? true,
            piPActive: pipActive,
            piPSupported: pipSupported,
            audioTracks: mappedAudioTracks,
            subtitleTracks: mappedSubtitleTracks,
            dynamicRange: dynamicRange,
            httpStatus: lastHTTPStatus
        )
    }

    private func emitSnapshot() {
        guard !closed, !listeners.isEmpty else { return }
        let snap = buildSnapshot()
        // A listener may subscribe again or close the player, which changes
        // or clears listeners: iterate a copy and stop once closed.
        for fn in Array(listeners.values) {
            if closed { break }
            fn(snap)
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

extension ApplePlayerView: KSPlayerLayerDelegate {
    func player(layer: KSPlayerLayer, state: KSPlayerState) {
        guard layer === playerLayer else { return }
        if let pipPanel, pipPanel.videoView !== layer.player.view {
            pipPanel.close()
        }
        // If KSPlayerLayer fell back to secondPlayerType, re-apply settings & view wiring.
        if pipPanel == nil, let view = layer.player.view, view.superview !== videoHostView {
            attachCurrentPlayerView()
            applyPlaybackSettings()
        }
        pipPanel?.updatePlayback(isPlaying: layer.player.isPlaying)
        switch state {
        case .initialized:
            stateString = "idle"
        case .preparing:
            stateString = "loading"
        case .readyToPlay:
            stateString = "ready"
            applyPlaybackSettings()
        case .buffering:
            stateString = "buffering"
            bufferingProgress = Double(layer.bufferingProgress)
        case .bufferFinished:
            stateString = "playing"
            bufferingProgress = 100
        case .paused:
            stateString = "paused"
        case .playedToTheEnd:
            stateString = "ended"
        case .error:
            stateString = "failed"
        }
        emitSnapshot()
    }

    func player(layer: KSPlayerLayer, currentTime: TimeInterval, totalTime: TimeInterval) {
        guard layer === playerLayer else { return }
        if currentTime.isFinite { currentPosition = max(0, currentTime) }
        if totalTime.isFinite { currentDuration = max(0, totalTime) }
        bufferingProgress = Double(layer.bufferingProgress)
    }

    func player(layer: KSPlayerLayer, finish error: Error?) {
        guard layer === playerLayer else { return }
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
