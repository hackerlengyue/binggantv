import AppKit

/// Hosts the existing renderer in its own AppKit window. AVKit's macOS
/// sample-buffer PiP mirrors the inline layer at its original dimensions.
@MainActor
final class PictureInPicturePanel: NSPanel {
    let hostView: NSView
    let videoView: NSView
    private let playbackButton: PiPButton
    private var onDismiss: ((Bool) -> Void)?
    private let onTogglePlayback: () -> Void
    private var activeVideoAspect: CGFloat

    init(
        hostView: NSView,
        videoView: NSView,
        subtitleView: EmbeddedSubtitleView,
        videoSize: CGSize,
        screen: NSScreen,
        onLayout: @escaping () -> Void,
        onTogglePlayback: @escaping () -> Void,
        onDismiss: @escaping (Bool) -> Void
    ) {
        self.hostView = hostView
        self.videoView = videoView
        self.onTogglePlayback = onTogglePlayback
        self.onDismiss = onDismiss
        playbackButton = PiPButton(size: 44)

        let visible = screen.visibleFrame
        let aspect = videoSize.width / videoSize.height
        activeVideoAspect = aspect
        let width = min(360, visible.width * 0.45, visible.height * 0.45 * aspect)
        let height = width / aspect
        let frame = CGRect(x: visible.maxX - width - 16, y: visible.minY + 16, width: width, height: height)
        super.init(contentRect: frame, styleMask: [.borderless, .resizable, .nonactivatingPanel], backing: .buffered, defer: false)

        isReleasedWhenClosed = false
        isFloatingPanel = true
        level = .floating
        hidesOnDeactivate = false
        collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary]
        backgroundColor = .black
        hasShadow = true
        title = "Picture in Picture"
        contentAspectRatio = videoSize
        let minWidth = min(width, max(160, 94 * aspect))
        contentMinSize = CGSize(width: minWidth, height: minWidth / aspect)

        let closeButton = makeButton(symbol: "xmark", label: "Close Picture in Picture", action: #selector(closeFromControls))
        let restoreButton = makeButton(symbol: "pip.exit", label: "Restore to Player Window", action: #selector(restoreFromControls))
        playbackButton.target = self
        playbackButton.action = #selector(togglePlayback)
        let content = PiPContentView(
            closeButton: closeButton,
            playbackButton: playbackButton,
            restoreButton: restoreButton,
            onLayout: onLayout
        )
        contentView = content

        // Move the transformed/filtered video host container with the renderer
        // still inside it so rotation, flips, zoom, and color filters survive
        // PiP entry, resize, live edits, and inline restoration, while keeping
        // the sibling subtitle overlay upright and unfiltered.
        hostView.removeFromSuperview()
        hostView.translatesAutoresizingMaskIntoConstraints = true
        hostView.autoresizingMask = []
        hostView.frame = content.bounds
        content.addSubview(hostView, positioned: .below, relativeTo: nil)
        subtitleView.removeFromSuperview()
        subtitleView.translatesAutoresizingMaskIntoConstraints = true
        subtitleView.autoresizingMask = []
        subtitleView.frame = content.bounds
        content.addSubview(subtitleView, positioned: .above, relativeTo: hostView)
        content.layoutSubtreeIfNeeded()
    }

    func updateVideoSize(_ videoSize: CGSize) {
        guard videoSize.width.isFinite, videoSize.height.isFinite, videoSize.width > 0, videoSize.height > 0 else { return }
        let aspect = videoSize.width / videoSize.height
        guard abs(aspect - activeVideoAspect) > 0.001 else { return }
        activeVideoAspect = aspect
        let currentSize = contentView?.bounds.size ?? contentRect(forFrameRect: frame).size
        contentAspectRatio = videoSize
        let visible = (screen ?? NSScreen.main)?.visibleFrame.size ?? CGSize(width: 1280, height: 800)
        let maxWidth = min(visible.width * 0.45, visible.height * 0.45 * aspect)
        let baseMinWidth = max(160, 94 * aspect)
        let area = max(currentSize.width * currentSize.height, baseMinWidth * (baseMinWidth / aspect))
        let desiredWidth = min(maxWidth, max(min(maxWidth, baseMinWidth), sqrt(area * aspect)))
        let desiredHeight = desiredWidth / aspect
        let clampedMinWidth = min(desiredWidth, baseMinWidth)
        contentMinSize = CGSize(width: clampedMinWidth, height: clampedMinWidth / aspect)
        let center = CGPoint(x: frame.midX, y: frame.midY)
        setContentSize(CGSize(width: desiredWidth, height: desiredHeight))
        setFrameOrigin(CGPoint(x: center.x - frame.width * 0.5, y: center.y - frame.height * 0.5))
        contentView?.needsLayout = true
        contentView?.layoutSubtreeIfNeeded()
    }

    override var canBecomeKey: Bool { true }

    func updatePlayback(isPlaying: Bool) {
        if isPlaying {
            playbackButton.setSymbol("pause.fill", label: "Pause")
        } else {
            playbackButton.setSymbol("play.fill", label: "Play")
        }
    }

    override func close() {
        dismiss(restore: false)
    }

    func dismiss(restore: Bool) {
        // Clear the callback before it runs so a re-entrant dismiss is a no-op, but
        // invoke it only *after* `super.close()`: the owner drops its last strong
        // reference to this panel inside the callback, and deallocating `self` before
        // `super.close()` returns would leave AppKit tearing down a freed window.
        guard let callback = onDismiss else { return }
        onDismiss = nil
        super.close()
        callback(restore)
    }

    private func makeButton(symbol: String, label: String, action: Selector) -> PiPButton {
        let button = PiPButton(size: 30)
        button.setSymbol(symbol, label: label)
        button.target = self
        button.action = action
        return button
    }

    @objc private func closeFromControls() { dismiss(restore: false) }
    @objc private func restoreFromControls() { dismiss(restore: true) }
    @objc private func togglePlayback() { onTogglePlayback() }
}

private final class PiPButton: NSButton {
    init(size: CGFloat) {
        super.init(frame: CGRect(x: 0, y: 0, width: size, height: size))
        isBordered = false
        imagePosition = .imageOnly
        contentTintColor = .white
        wantsLayer = true
        layer?.backgroundColor = NSColor.black.withAlphaComponent(0.65).cgColor
        layer?.cornerRadius = size / 2
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) has not been implemented") }

    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }

    func setSymbol(_ symbol: String, label: String) {
        guard toolTip != label else { return }
        image = NSImage(systemSymbolName: symbol, accessibilityDescription: label)
        toolTip = label
        setAccessibilityLabel(label)
    }
}

private final class PiPContentView: NSView {
    private let closeButton: PiPButton
    private let playbackButton: PiPButton
    private let restoreButton: PiPButton
    private let onLayout: () -> Void
    private var buttons: [PiPButton] { [closeButton, playbackButton, restoreButton] }
    private var hoverArea: NSTrackingArea?

    init(closeButton: PiPButton, playbackButton: PiPButton, restoreButton: PiPButton, onLayout: @escaping () -> Void) {
        self.closeButton = closeButton
        self.playbackButton = playbackButton
        self.restoreButton = restoreButton
        self.onLayout = onLayout
        super.init(frame: .zero)
        wantsLayer = true
        layer?.backgroundColor = NSColor.black.cgColor
        layer?.masksToBounds = true
        for button in buttons {
            button.isHidden = true
            addSubview(button)
        }
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) has not been implemented") }

    override func layout() {
        super.layout()
        onLayout()
        closeButton.setFrameOrigin(CGPoint(x: 8, y: bounds.maxY - closeButton.frame.height - 8))
        playbackButton.setFrameOrigin(CGPoint(x: bounds.midX - playbackButton.frame.width / 2, y: bounds.midY - playbackButton.frame.height / 2))
        restoreButton.setFrameOrigin(CGPoint(x: bounds.maxX - restoreButton.frame.width - 8, y: closeButton.frame.minY))
    }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let hoverArea { removeTrackingArea(hoverArea) }
        let area = NSTrackingArea(rect: .zero, options: [.mouseEnteredAndExited, .activeAlways, .inVisibleRect], owner: self)
        addTrackingArea(area)
        hoverArea = area
    }

    override func mouseEntered(with event: NSEvent) {
        buttons.forEach { $0.isHidden = false }
    }

    override func mouseExited(with event: NSEvent) {
        buttons.forEach { $0.isHidden = true }
    }

    override func hitTest(_ point: NSPoint) -> NSView? {
        guard let hit = super.hitTest(point) else { return nil }
        return hit is PiPButton ? hit : self
    }

    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }

    override func mouseDown(with event: NSEvent) {
        window?.performDrag(with: event)
    }
}
