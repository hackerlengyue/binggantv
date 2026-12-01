//
//  MetalPlayView.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/11.
//

import AVFoundation
import Combine
import CoreMedia
#if canImport(MetalKit)
import MetalKit
#endif
public protocol DisplayLayerDelegate: NSObjectProtocol {
    func change(displayLayer: AVSampleBufferDisplayLayer)
}

public protocol VideoOutput: FrameOutput {
    var displayLayerDelegate: DisplayLayerDelegate? { get set }
    var options: KSOptions { get set }
    var displayLayer: AVSampleBufferDisplayLayer { get }
    var pixelBuffer: PixelBufferProtocol? { get }
    init(options: KSOptions)
    func invalidate()
    func readNextFrame()
}

public final class MetalPlayView: UIView, VideoOutput {
    public var displayLayer: AVSampleBufferDisplayLayer {
        displayView.displayLayer
    }

    private var isDovi: Bool = false
    private var formatDescription: CMFormatDescription? {
        didSet {
            options.updateVideo(refreshRate: fps, isDovi: isDovi, formatDescription: formatDescription)
        }
    }

    private var fps = Float(60) {
        didSet {
            if fps != oldValue {
                if KSOptions.preferredFrame {
                    let preferredFramesPerSecond = ceil(fps)
                    if #available(iOS 15.0, tvOS 15.0, macOS 14.0, *) {
                        displayLink.preferredFrameRateRange = CAFrameRateRange(minimum: preferredFramesPerSecond, maximum: 2 * preferredFramesPerSecond, __preferred: preferredFramesPerSecond)
                    } else {
                        displayLink.preferredFramesPerSecond = Int(preferredFramesPerSecond) << 1
                    }
                }
                options.updateVideo(refreshRate: fps, isDovi: isDovi, formatDescription: formatDescription)
            }
        }
    }

    public private(set) var pixelBuffer: PixelBufferProtocol?
    /// 用displayLink会导致锁屏无法draw，
    /// 用DispatchSourceTimer的话，在播放4k视频的时候repeat的时间会变长,
    /// 用MTKView的draw(in:)也是不行，会卡顿
    private var displayLink: CADisplayLink!
//    private let timer = DispatchSource.makeTimerSource(queue: DispatchQueue.main)
    public var options: KSOptions
    public weak var renderSource: OutputRenderSourceDelegate?
    // AVSampleBufferAudioRenderer AVSampleBufferRenderSynchronizer AVSampleBufferDisplayLayer
    private var displayView = AVSampleBufferDisplayView()

    private var _metalView: MetalView?
    private var metalView: MetalView {
        if let existing = _metalView {
            return existing
        }
        let view = MetalView()
        view.contentMode = contentMode
        addSubview(view)
        _metalView = view
        return view
    }
    public weak var displayLayerDelegate: DisplayLayerDelegate?
    public init(options: KSOptions) {
        self.options = options
        super.init(frame: .zero)
        addSubview(displayView)
        //        displayLink = CADisplayLink(block: renderFrame)
        displayLink = CADisplayLink(target: self, selector: #selector(renderFrame))
        // 一定要用common。不然在视频上面操作view的话，那就会卡顿了。
        displayLink.add(to: .main, forMode: .common)
        pause()
    }

    public func play() {
        displayLink.isPaused = false
    }

    public func pause() {
        displayLink.isPaused = true
    }

    @available(*, unavailable)
    required init(coder _: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    override public func didAddSubview(_ subview: UIView) {
        super.didAddSubview(subview)
        #if os(macOS)
        subview.translatesAutoresizingMaskIntoConstraints = true
        subview.autoresizingMask = [.width, .height]
        subview.frame = bounds
        #else
        subview.translatesAutoresizingMaskIntoConstraints = false
        NSLayoutConstraint.activate([
            subview.leftAnchor.constraint(equalTo: leftAnchor),
            subview.topAnchor.constraint(equalTo: topAnchor),
            subview.bottomAnchor.constraint(equalTo: bottomAnchor),
            subview.rightAnchor.constraint(equalTo: rightAnchor),
        ])
        #endif
    }

    override public var contentMode: UIViewContentMode {
        didSet {
            _metalView?.contentMode = contentMode
            CATransaction.begin()
            CATransaction.setDisableActions(true)
            switch contentMode {
            case .scaleToFill:
                displayView.displayLayer.videoGravity = .resize
            case .scaleAspectFit, .center:
                displayView.displayLayer.videoGravity = .resizeAspect
            case .scaleAspectFill:
                displayView.displayLayer.videoGravity = .resizeAspectFill
            default:
                break
            }
            CATransaction.commit()
        }
    }

    #if canImport(UIKit)
    override public func touchesMoved(_ touches: Set<UITouch>, with: UIEvent?) {
        if options.display == .plane {
            super.touchesMoved(touches, with: with)
        } else if let touch = touches.first {
            options.display.touchesMoved(touch: touch)
        }
    }
    #else
    override public func touchesMoved(with event: NSEvent) {
        if options.display == .plane {
            super.touchesMoved(with: event)
        } else if let touch = event.allTouches().first {
            options.display.touchesMoved(touch: touch)
        }
    }
    #endif

    public func flush() {
        pixelBuffer = nil
        isDovi = false
        formatDescription = nil
        if displayView.isHidden {
            _metalView?.clear()
        } else {
            displayView.displayLayer.flushAndRemoveImage()
        }
    }

    public func invalidate() {
        displayLink.invalidate()
    }

    public func readNextFrame() {
        draw(force: true)
    }

    deinit {
        displayLink?.invalidate()
    }
}

extension MetalPlayView {
    @objc private func renderFrame() {
        draw(force: false)
    }

    private func draw(force: Bool) {
        autoreleasepool {
            guard let frame = renderSource?.getVideoOutputRender(force: force) else {
                return
            }
            pixelBuffer = frame.corePixelBuffer
            guard let pixelBuffer else {
                return
            }
            isDovi = frame.isDovi
            fps = KSOptions.boundedVideoFrameRate(frame.fps)
            let cmtime = frame.cmtime
            if let pixelBuffer = pixelBuffer.cvPixelBuffer, options.isUseDisplayLayer() {
                if displayView.isHidden {
                    displayView.isHidden = false
                    if let existingMetalView = _metalView {
                        existingMetalView.isHidden = true
                        existingMetalView.clear()
                    }
                }
                frame.edrMetaData?.attachMissingMetadata(to: pixelBuffer)
                checkFormatDescription(pixelBuffer: pixelBuffer)
                set(pixelBuffer: pixelBuffer, time: cmtime)
            } else {
                let metalView = self.metalView
                if !displayView.isHidden {
                    displayView.isHidden = true
                    metalView.isHidden = false
                    displayView.displayLayer.flushAndRemoveImage()
                }
                let par = pixelBuffer.size
                let sar = pixelBuffer.aspectRatio
                let size: CGSize
                if options.display == .plane {
                    if let dar = options.customizeDar(sar: sar, par: par) {
                        size = CGSize(width: par.width, height: par.width * dar.height / dar.width)
                    } else {
                        size = CGSize(width: par.width, height: par.height * sar.height / sar.width)
                    }
                } else {
                    size = KSOptions.sceneSize
                }
                checkFormatDescription(pixelBuffer: pixelBuffer)
                metalView.draw(pixelBuffer: pixelBuffer, frame: frame, display: options.display, size: size)
            }
            renderSource?.setVideo(time: cmtime, position: frame.position)
        }
    }

    private func checkFormatDescription(pixelBuffer: PixelBufferProtocol) {
        // Core Video attachments can change independently of FFmpeg frame metadata.
        if formatDescription == nil || !pixelBuffer.matche(formatDescription: formatDescription!) {
            if formatDescription != nil {
                // Mid-stream format change: the replacement display view must
                // keep the aspect gravity chosen through contentMode, or the
                // picture jumps back to its default framing. It must also keep
                // its visibility: on the Metal path a visible (empty) display
                // view would cover the Metal output.
                let gravity = displayView.displayLayer.videoGravity
                let wasHidden = displayView.isHidden
                CATransaction.begin()
                CATransaction.setDisableActions(true)
                displayView.removeFromSuperview()
                let replacement = AVSampleBufferDisplayView(frame: bounds)
                replacement.displayLayer.videoGravity = gravity
                replacement.isHidden = wasHidden
                displayView = replacement
                addSubview(replacement)
                CATransaction.commit()
                displayLayerDelegate?.change(displayLayer: replacement.displayLayer)
            }
            formatDescription = pixelBuffer.formatDescription
        }
    }

    private func set(pixelBuffer: CVPixelBuffer, time: CMTime) {
        guard let formatDescription else { return }
        displayView.enqueue(imageBuffer: pixelBuffer, formatDescription: formatDescription, time: time)
    }
}

class MetalView: UIView {
    private static let fallbackColorSpace = CGColorSpace(name: CGColorSpace.sRGB)
    private let render = MetalRender()
    #if canImport(UIKit)
    override public class var layerClass: AnyClass { CAMetalLayer.self }
    #else
    override func makeBackingLayer() -> CALayer {
        let layer = CAMetalLayer()
        configure(layer)
        return layer
    }
    #endif
    var metalLayer: CAMetalLayer? { layer as? CAMetalLayer }

    init() {
        super.init(frame: .zero)
        #if canImport(UIKit)
        if let metalLayer { configure(metalLayer) }
        #else
        wantsLayer = true
        syncBackingScale()
        #endif
    }

    private func configure(_ layer: CAMetalLayer) {
        // nil on a machine without Metal: the layer stays unusable and
        // `nextDrawable()` returns nil, so `clear()`/`draw()` become no-ops.
        layer.device = MetalRender.device
        layer.framebufferOnly = true
    }

    #if !canImport(UIKit)
    private func syncBackingScale() {
        metalLayer?.contentsScale = window?.backingScaleFactor ?? NSScreen.main?.backingScaleFactor ?? 2
    }

    override func viewDidMoveToWindow() {
        super.viewDidMoveToWindow()
        syncBackingScale()
    }

    override func viewDidChangeBackingProperties() {
        super.viewDidChangeBackingProperties()
        syncBackingScale()
    }
    #endif

    @available(*, unavailable)
    required init?(coder _: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    func clear() {
        if let metalLayer, metalLayer.device != nil, let drawable = metalLayer.nextDrawable() {
            render.clear(drawable: drawable)
        }
    }

    func draw(pixelBuffer: PixelBufferProtocol, frame: VideoVTBFrame, display: DisplayEnum, size: CGSize) {
        guard let metalLayer, metalLayer.device != nil,
              size.width.isFinite, size.height.isFinite, size.width >= 1, size.height >= 1 else { return }
        let scale = min(1, 16_384 / max(size.width, size.height))
        let drawableSize = CGSize(width: min(16_384, max(1, size.width * scale)), height: min(16_384, max(1, size.height * scale)))
        if metalLayer.drawableSize != drawableSize {
            metalLayer.drawableSize = drawableSize
        }
        let pixelFormat = KSOptions.colorPixelFormat(bitDepth: pixelBuffer.bitDepth)
        if metalLayer.pixelFormat != pixelFormat {
            metalLayer.pixelFormat = pixelFormat
        }
        let colorspace = pixelBuffer.resolvedColorSpace ?? Self.fallbackColorSpace
        if metalLayer.colorspace != colorspace {
            metalLayer.colorspace = colorspace
            KSLog("[video] CAMetalLayer colorspace \(String(describing: colorspace))")
        }
        #if !os(tvOS)
        if #available(iOS 16.0, *) {
            let name = colorspace?.name
            let wantsEDR = name == CGColorSpace.itur_2100_PQ || name == CGColorSpace.itur_2100_HLG ||
                name == CGColorSpace.displayP3_PQ || name == CGColorSpace.displayP3_HLG
            if metalLayer.wantsExtendedDynamicRangeContent != wantsEDR {
                metalLayer.wantsExtendedDynamicRangeContent = wantsEDR
                KSLog("[video] CAMetalLayer wantsExtendedDynamicRangeContent \(wantsEDR)")
            }
            let metadata = wantsEDR ? frame.edrMetadata : nil
            if metalLayer.edrMetadata != metadata {
                metalLayer.edrMetadata = metadata
            }
        }
        #endif
        guard let drawable = metalLayer.nextDrawable() else {
            KSLog("[video] CAMetalLayer not readyForMoreMediaData")
            return
        }
        render.draw(pixelBuffer: pixelBuffer, display: display, drawable: drawable)
    }
}

#if !canImport(UIKit)
/// macOS AVSampleBufferDisplayLayer creates internal sublayers
/// (AVSampleBufferDisplayLayerVideoContainerLayer / FigVideoLayer) whose
/// initial bounds/sublayerTransform animate from the top-right corner into the
/// center over Core Animation's default 0.25 s duration on the first frame.
/// Stripping implicit actions on the layer and every inserted descendant keeps
/// the first frame appearing cleanly in place with zero diagonal slide-in.
final class NonAnimatingSampleBufferDisplayLayer: AVSampleBufferDisplayLayer {
    private static let disabledActions: [String: CAAction] = [
        "bounds": NSNull(),
        "position": NSNull(),
        "frame": NSNull(),
        "transform": NSNull(),
        "sublayerTransform": NSNull(),
        "contents": NSNull(),
        "contentsRect": NSNull(),
        "sublayers": NSNull(),
        "hidden": NSNull(),
        "opacity": NSNull(),
        "videoGravity": NSNull(),
    ]

    override func action(forKey _: String) -> CAAction? {
        nil
    }

    func suppressSublayerAnimations() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        Self.disableRecursively(self)
        CATransaction.commit()
    }

    private static func disableRecursively(_ layer: CALayer) {
        layer.actions = disabledActions
        layer.removeAllAnimations()
        for sub in layer.sublayers ?? [] {
            disableRecursively(sub)
        }
    }

    override func addSublayer(_ layer: CALayer) {
        Self.disableRecursively(layer)
        super.addSublayer(layer)
        Self.disableRecursively(layer)
    }

    override func insertSublayer(_ layer: CALayer, at idx: UInt32) {
        Self.disableRecursively(layer)
        super.insertSublayer(layer, at: idx)
        Self.disableRecursively(layer)
    }

    override func insertSublayer(_ layer: CALayer, below sibling: CALayer?) {
        Self.disableRecursively(layer)
        super.insertSublayer(layer, below: sibling)
        Self.disableRecursively(layer)
    }

    override func insertSublayer(_ layer: CALayer, above sibling: CALayer?) {
        Self.disableRecursively(layer)
        super.insertSublayer(layer, above: sibling)
        Self.disableRecursively(layer)
    }

    override func replaceSublayer(_ oldLayer: CALayer, with newLayer: CALayer) {
        Self.disableRecursively(newLayer)
        super.replaceSublayer(oldLayer, with: newLayer)
        Self.disableRecursively(newLayer)
    }

    override func layoutSublayers() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        super.layoutSublayers()
        CATransaction.commit()
    }
}
#endif

class AVSampleBufferDisplayView: UIView {
    #if canImport(UIKit)
    override public class var layerClass: AnyClass { AVSampleBufferDisplayLayer.self }
    var displayLayer: AVSampleBufferDisplayLayer {
        // swiftlint:disable force_cast
        layer as! AVSampleBufferDisplayLayer
        // swiftlint:enable force_cast
    }
    #else
    private let nonAnimatingDisplayLayer = NonAnimatingSampleBufferDisplayLayer()
    var displayLayer: AVSampleBufferDisplayLayer { nonAnimatingDisplayLayer }
    #endif

    override init(frame: CGRect) {
        super.init(frame: frame)
        #if !canImport(UIKit)
        wantsLayer = true
        layer?.backgroundColor = NSColor.black.cgColor
        layer?.masksToBounds = true
        displayLayer.backgroundColor = NSColor.black.cgColor
        displayLayer.masksToBounds = true
        displayLayer.videoGravity = .resizeAspect
        displayLayer.contentsScale = NSScreen.main?.backingScaleFactor ?? 2.0
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        displayLayer.frame = bounds
        nonAnimatingDisplayLayer.suppressSublayerAnimations()
        CATransaction.commit()
        layer?.addSublayer(displayLayer)
        #endif
        var controlTimebase: CMTimebase?
        CMTimebaseCreateWithSourceClock(allocator: kCFAllocatorDefault, sourceClock: CMClockGetHostTimeClock(), timebaseOut: &controlTimebase)
        if let controlTimebase {
            displayLayer.controlTimebase = controlTimebase
            CMTimebaseSetTime(controlTimebase, time: .zero)
            CMTimebaseSetRate(controlTimebase, rate: 1.0)
        }
    }

    #if !canImport(UIKit)
    private func syncDisplayLayerScale() {
        let scale = window?.backingScaleFactor ?? NSScreen.main?.backingScaleFactor ?? 2.0
        if displayLayer.contentsScale != scale {
            displayLayer.contentsScale = scale
        }
    }

    override func viewDidMoveToWindow() {
        super.viewDidMoveToWindow()
        syncDisplayLayerScale()
    }

    override func viewDidChangeBackingProperties() {
        super.viewDidChangeBackingProperties()
        syncDisplayLayerScale()
    }

    override func layout() {
        super.layout()
        syncDisplayLayerScale()
        if displayLayer.frame != bounds {
            CATransaction.begin()
            CATransaction.setDisableActions(true)
            displayLayer.frame = bounds
            CATransaction.commit()
        }
    }
    #endif

    @available(*, unavailable)
    required init?(coder _: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    func enqueue(imageBuffer: CVPixelBuffer, formatDescription: CMVideoFormatDescription, time: CMTime) {
        // Recover the layer *before* handing it this frame: flushing after
        // enqueue threw away the very frame meant to resume decoding (e.g.
        // after returning from background), leaving a black/frozen picture.
        var needsFlush = displayLayer.status == .failed
        if #available(macOS 11.0, iOS 14, tvOS 14, *), displayLayer.requiresFlushToResumeDecoding {
            needsFlush = true
        }
        if needsFlush {
            KSLog("[video] AVSampleBufferDisplayLayer failed/requiresFlushToResumeDecoding so flush")
            displayLayer.flush()
        }
        guard displayLayer.isReadyForMoreMediaData else {
            if let timebase = displayLayer.controlTimebase {
                KSLog("[video] AVSampleBufferDisplayLayer not readyForMoreMediaData. video time \(time), controlTime \(CMTimebaseGetTime(timebase))")
            }
            return
        }
        var timing = CMSampleTimingInfo(duration: .invalid, presentationTimeStamp: .zero, decodeTimeStamp: .invalid)
        //        var timing = CMSampleTimingInfo(duration: .invalid, presentationTimeStamp: time, decodeTimeStamp: .invalid)
        var sampleBuffer: CMSampleBuffer?
        _ = withUnsafePointer(to: &timing) { timingPtr in
            CMSampleBufferCreateReadyWithImageBuffer(
                allocator: kCFAllocatorDefault,
                imageBuffer: imageBuffer,
                formatDescription: formatDescription,
                sampleTiming: timingPtr,
                sampleBufferOut: &sampleBuffer
            )
        }
        if let sampleBuffer {
            if let attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, createIfNecessary: true),
               CFArrayGetCount(attachments) > 0
            {
                let dic = unsafeBitCast(CFArrayGetValueAtIndex(attachments, 0), to: CFMutableDictionary.self)
                CFDictionarySetValue(
                    dic,
                    Unmanaged.passUnretained(kCMSampleAttachmentKey_DisplayImmediately).toOpaque(),
                    Unmanaged.passUnretained(kCFBooleanTrue).toOpaque()
                )
            }
            displayLayer.enqueue(sampleBuffer)
        }
    }
}

#if os(macOS)
import CoreVideo

class CADisplayLink {
    /// nil when no display is available (e.g. headless/clamshell without an
    /// external screen): the link then simply never fires instead of crashing.
    private let displayLink: CVDisplayLink?
    private var runloop: RunLoop?
    private var usesMainRunLoop = false
    private var mode = RunLoop.Mode.default
    private let dispatchLock = NSLock()
    private var pendingMainDispatch = false
    private var invalidated = false
    /// Mirrors isPaused under dispatchLock so a callback queued just before a
    /// pause does not render a frame afterwards.
    private var paused = true
    public var preferredFramesPerSecond = 60
    @available(macOS 12.0, *)
    public var preferredFrameRateRange: CAFrameRateRange {
        get {
            CAFrameRateRange()
        }
        set {}
    }

    public var timestamp: TimeInterval {
        var timeStamp = CVTimeStamp()
        if let displayLink, CVDisplayLinkGetCurrentTime(displayLink, &timeStamp) == kCVReturnSuccess, (timeStamp.flags & CVTimeStampFlags.hostTimeValid.rawValue) != 0 {
            return TimeInterval(timeStamp.hostTime / NSEC_PER_SEC)
        }
        return 0
    }

    public var duration: TimeInterval {
        displayLink.map { CVDisplayLinkGetActualOutputVideoRefreshPeriod($0) } ?? 0
    }

    public var targetTimestamp: TimeInterval {
        duration + timestamp
    }

    public var isPaused: Bool {
        get {
            guard let displayLink else { return true }
            return !CVDisplayLinkIsRunning(displayLink)
        }
        set {
            dispatchLock.lock()
            // An invalidated link must never be restarted.
            let isInvalid = invalidated
            paused = newValue || isInvalid
            dispatchLock.unlock()
            guard let displayLink else { return }
            if newValue || isInvalid {
                if CVDisplayLinkIsRunning(displayLink) {
                    CVDisplayLinkStop(displayLink)
                }
            } else {
                if !CVDisplayLinkIsRunning(displayLink) {
                    CVDisplayLinkStart(displayLink)
                }
            }
        }
    }

    public init(target: NSObject, selector: Selector) {
        var displayLink: CVDisplayLink?
        CVDisplayLinkCreateWithActiveCGDisplays(&displayLink)
        self.displayLink = displayLink
        guard let displayLink else {
            KSLog("[video] CVDisplayLinkCreateWithActiveCGDisplays failed")
            return
        }
        CVDisplayLinkSetOutputHandler(displayLink) { [weak self, weak target] _, _, _, _, _ in
            guard let self else { return kCVReturnSuccess }
            self.dispatchLock.lock()
            let isMain = self.usesMainRunLoop
            let shouldSkip = self.invalidated || self.paused || self.runloop == nil || (isMain && self.pendingMainDispatch)
            if !shouldSkip && isMain {
                self.pendingMainDispatch = true
            }
            let rl = self.runloop
            let m = self.mode
            self.dispatchLock.unlock()
            if shouldSkip {
                return kCVReturnSuccess
            }
            if isMain {
                DispatchQueue.main.async { [weak self, weak target] in
                    guard let self else { return }
                    self.dispatchLock.lock()
                    self.pendingMainDispatch = false
                    let isInvalid = self.invalidated || self.paused
                    self.dispatchLock.unlock()
                    guard !isInvalid, let target else { return }
                    _ = target.perform(selector, with: self)
                }
            } else if let target {
                rl?.perform(selector, target: target, argument: self, order: 0, modes: [m])
            }
            return kCVReturnSuccess
        }
    }

    public init(block: @escaping (() -> Void)) {
        var displayLink: CVDisplayLink?
        CVDisplayLinkCreateWithActiveCGDisplays(&displayLink)
        self.displayLink = displayLink
        guard let displayLink else {
            KSLog("[video] CVDisplayLinkCreateWithActiveCGDisplays failed")
            return
        }
        CVDisplayLinkSetOutputHandler(displayLink) { _, _, _, _, _ in
            block()
            return kCVReturnSuccess
        }
    }

    deinit {
        // The CVDisplayLink thread keeps running (and calling the handler)
        // until stopped; never leave it alive past its owner.
        invalidate()
    }

    open func add(to runloop: RunLoop, forMode mode: RunLoop.Mode) {
        dispatchLock.lock()
        self.runloop = runloop
        usesMainRunLoop = runloop === RunLoop.main
        self.mode = mode
        dispatchLock.unlock()
    }

    public func invalidate() {
        dispatchLock.lock()
        guard !invalidated else {
            dispatchLock.unlock()
            return
        }
        invalidated = true
        runloop = nil
        pendingMainDispatch = false
        dispatchLock.unlock()
        isPaused = true
        if let displayLink {
            CVDisplayLinkSetOutputHandler(displayLink) { _, _, _, _, _ in
                kCVReturnError
            }
        }
    }
}
#endif
