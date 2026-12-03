import AppKit

/// Hosts the existing renderer in its own AppKit window. AVKit's macOS
/// sample-buffer PiP mirrors the inline layer at its original dimensions.
@MainActor
final class PictureInPicturePanel: NSPanel {
    let videoView: NSView
    private let playbackButton: PiPButton
    private var onDismiss: ((Bool) -> Void)?
    private let onTogglePlayback: () -> Void

    init(videoView: NSView, subtitleView: EmbeddedSubtitleView, videoSize: CGSize, screen: NSScreen, onTogglePlayback: @escaping () -> Void, onDismiss: @escaping (Bool) -> Void) {
        self.videoView = videoView
        self.onTogglePlayback = onTogglePlayback
        self.onDismiss = onDismiss
        playbackButton = PiPButton(size: 44)

        let visible = screen.visibleFrame
        let aspect = videoSize.width / videoSize.height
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
        let content = PiPContentView(closeButton: closeButton, playbackButton: playbackButton, restoreButton: restoreButton)
        contentView = content

        // Keep the render layers and their current frame attached to the same
        // view as it moves between windows. Only the view's viewport changes.
        videoView.removeFromSuperview()
        videoView.translatesAutoresizingMaskIntoConstraints = true
        videoView.frame = content.bounds
        videoView.autoresizingMask = [.width, .height]
        content.addSubview(videoView, positioned: .below, relativeTo: nil)
        subtitleView.removeFromSuperview()
        subtitleView.translatesAutoresizingMaskIntoConstraints = false
        content.addSubview(subtitleView, positioned: .above, relativeTo: videoView)
        NSLayoutConstraint.activate([
            subtitleView.leadingAnchor.constraint(equalTo: content.leadingAnchor),
            subtitleView.trailingAnchor.constraint(equalTo: content.trailingAnchor),
            subtitleView.topAnchor.constraint(equalTo: content.topAnchor),
            subtitleView.bottomAnchor.constraint(equalTo: content.bottomAnchor),
        ])
        content.layoutSubtreeIfNeeded()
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
    private var buttons: [PiPButton] { [closeButton, playbackButton, restoreButton] }
    private var hoverArea: NSTrackingArea?

    init(closeButton: PiPButton, playbackButton: PiPButton, restoreButton: PiPButton) {
        self.closeButton = closeButton
        self.playbackButton = playbackButton
        self.restoreButton = restoreButton
        super.init(frame: .zero)
        for button in buttons {
            button.isHidden = true
            addSubview(button)
        }
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) has not been implemented") }

    override func layout() {
        super.layout()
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
