//
//  MetalPlayView.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/11.
//

import AVFoundation
import Combine
import CoreMedia
import os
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
    /// Submits a preview without advancing the playback clock. A false
    /// completion leaves the frame queued for another capacity update.
    @MainActor
    func presentPausedSeekFrame(_ frame: VideoVTBFrame,
                                isCurrent: @escaping @MainActor () -> Bool,
                                completion: @escaping @MainActor (Bool) -> Void)
}

public extension VideoOutput {
    @MainActor
    func presentPausedSeekFrame(_: VideoVTBFrame,
                                isCurrent: @escaping @MainActor () -> Bool,
                                completion: @escaping @MainActor (Bool) -> Void) {
        guard isCurrent() else {
            completion(false)
            return
        }
        readNextFrame()
        completion(true)
    }
}

enum VideoSubmissionResult {
    case presented
    case backpressure
    case discarded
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
    public weak var renderSource: OutputRenderSourceDelegate? {
        didSet {
            if oldValue !== renderSource {
                discardPendingPlaybackFrame()
            }
        }
    }
    // AVSampleBufferAudioRenderer AVSampleBufferRenderSynchronizer AVSampleBufferDisplayLayer
    private var displayView = AVSampleBufferDisplayView()
    var isDisplayLayerReady: (AVSampleBufferDisplayLayer, CMTime) -> Bool = { layer, _ in layer.isReadyForMoreMediaData }
    var acquireMetalDrawable: (CAMetalLayer) -> CAMetalDrawable? = { $0.nextDrawable() }
    private var pendingPlaybackFrame: VideoVTBFrame?
    var hasPendingPlaybackFrame: Bool { pendingPlaybackFrame != nil }
    private let invalidation = OSAllocatedUnfairLock(initialState: false)
    private var isInvalidated: Bool { invalidation.withLock { $0 } }
    private var isPlaying = false
    private var isPreloadingFrame = false {
        didSet { displayLink.isPaused = !isPlaying && !isPreloadingFrame }
    }
    private var submittingPlaybackGeneration: Int?
    private var playbackDrawGeneration = 0
    private var previewDrawGeneration = 0

    private var _metalView: MetalView?
    private var metalView: MetalView {
        if let existing = _metalView {
            return existing
        }
        let view = MetalView(invalidation: invalidation)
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
        guard !isInvalidated else { return }
        isPlaying = true
        displayLink.isPaused = false
    }

    public func pause() {
        if isPlaying {
            playbackDrawGeneration &+= 1
        }
        isPlaying = false
        displayLink.isPaused = !isPreloadingFrame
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
        get {
            #if canImport(UIKit)
            return super.contentMode
            #else
            // Mirror the layer that actually presents the picture. The
            // inherited AppKit getter inspects `backingLayer`, which this
            // container does not use, so it reported `.scaleToFill` for a
            // display layer already running at `.resizeAspect` and callers
            // (aspect-mode buttons, forced 16:9/4:3 on open) skipped their
            // assignment.
            switch displayView.displayLayer.videoGravity {
            case .resize:
                return .scaleToFill
            case .resizeAspectFill:
                return .scaleAspectFill
            default:
                return .scaleAspectFit
            }
            #endif
        }
        set {
            super.contentMode = newValue
            _metalView?.contentMode = newValue
            CATransaction.begin()
            CATransaction.setDisableActions(true)
            switch newValue {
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

    func discardPendingPlaybackFrame() {
        playbackDrawGeneration &+= 1
        pendingPlaybackFrame = nil
        submittingPlaybackGeneration = nil
        isPreloadingFrame = false
    }

    public func flush() {
        discardPendingPlaybackFrame()
        previewDrawGeneration &+= 1
        pixelBuffer = nil
        isDovi = false
        formatDescription = nil
        if displayView.isHidden {
            if isInvalidated { return }
            _metalView?.clear(acquire: acquireMetalDrawable)
        } else {
            displayView.displayLayer.flushAndRemoveImage()
        }
    }

    public nonisolated func invalidate() {
        // The engine can be released on a worker. Fence drawable commits
        // immediately, then release display and view state on the main actor.
        let didInvalidate = invalidation.withLock { invalidated in
            guard !invalidated else { return false }
            invalidated = true
            return true
        }
        if didInvalidate {
            runOnMainThread { self.finishInvalidation() }
        }
    }

    @MainActor
    private func finishInvalidation() {
        isPlaying = false
        discardPendingPlaybackFrame()
        previewDrawGeneration &+= 1
        _metalView?.cancelPendingClear()
        displayLink.invalidate()
    }

    public func readNextFrame() {
        draw(force: true)
    }

    func retryPreloadFrame() {
        guard !isPlaying, isPreloadingFrame else { return }
        draw(force: true)
    }

    @MainActor
    public func presentPausedSeekFrame(_ frame: VideoVTBFrame,
                                       isCurrent: @escaping @MainActor () -> Bool,
                                       completion: @escaping @MainActor (Bool) -> Void) {
        submitPausedSeekFrame(frame, isCurrent: isCurrent) { completion($0 == .presented) }
    }

    @MainActor
    func submitPausedSeekFrame(_ frame: VideoVTBFrame,
                               isCurrent: @escaping @MainActor () -> Bool,
                               completion: @escaping @MainActor (VideoSubmissionResult) -> Void) {
        autoreleasepool {
            guard !isInvalidated, let pixelBuffer = frame.corePixelBuffer else {
                completion(.discarded)
                return
            }
            let generation = previewDrawGeneration
            present(frame, pixelBuffer: pixelBuffer, isCurrent: { [weak self] in
                self?.previewDrawGeneration == generation && isCurrent()
            }, completion: completion)
        }
    }

    deinit {
        displayLink?.invalidate()
    }
}

extension MetalPlayView {
    @objc func renderFrame() {
        guard isPlaying || isPreloadingFrame else { return }
        draw(force: !isPlaying)
    }

    private func draw(force: Bool) {
        autoreleasepool {
            guard !isInvalidated, submittingPlaybackGeneration == nil, let renderSource else { return }
            let generation = playbackDrawGeneration
            let frame = pendingPlaybackFrame ?? renderSource.getVideoOutputRender(force: force)
            guard playbackDrawGeneration == generation else { return }
            if force {
                // An empty decode queue can refill while paused. Keep the
                // preload alive until the demuxer actually exhausts video.
                isPreloadingFrame = frame != nil || (renderSource as? MEPlayerItem)?.hasExhaustedVideoFrames == false
            }
            guard let frame, let pixelBuffer = frame.corePixelBuffer else { return }
            // An outstanding preview can occupy Metal's only drawable request.
            pendingPlaybackFrame = frame
            submittingPlaybackGeneration = generation
            present(frame, pixelBuffer: pixelBuffer, isCurrent: { [weak self] in
                self?.playbackDrawGeneration == generation
            }, completion: { [weak self, weak renderSource] result in
                guard let self, self.submittingPlaybackGeneration == generation else { return }
                self.submittingPlaybackGeneration = nil
                guard self.playbackDrawGeneration == generation, result != .backpressure else { return }
                self.pendingPlaybackFrame = nil
                guard result == .presented else { return }
                self.isPreloadingFrame = false
                renderSource?.setVideo(time: frame.presentationTime, position: frame.position)
            })
        }
    }

    private func present(_ frame: VideoVTBFrame, pixelBuffer: PixelBufferProtocol,
                         isCurrent: @escaping @MainActor () -> Bool,
                         completion: @escaping @MainActor (VideoSubmissionResult) -> Void) {
        isDovi = frame.isDovi
        fps = KSOptions.boundedVideoFrameRate(frame.fps)
        if let imageBuffer = pixelBuffer.cvPixelBuffer, options.isUseDisplayLayer() {
            if displayView.isHidden {
                displayView.isHidden = false
                if let existingMetalView = _metalView {
                    existingMetalView.clear(acquire: acquireMetalDrawable)
                }
            }
            frame.edrMetaData?.attachMissingMetadata(to: imageBuffer)
            checkFormatDescription(pixelBuffer: imageBuffer)
            guard let formatDescription, isCurrent() else {
                completion(.discarded)
                return
            }
            let result = displayView.enqueue(imageBuffer: imageBuffer, formatDescription: formatDescription,
                                             time: frame.presentationTime, isReady: { layer in
                isDisplayLayerReady(layer, frame.presentationTime) && isCurrent()
            }, commit: { layer, sampleBuffer in
                publishFrame(pixelBuffer) {
                    layer.enqueue(sampleBuffer)
                    return layer.status != .failed
                }
            })
            completion(result)
        } else {
            let metalView = self.metalView
            if !displayView.isHidden {
                displayView.isHidden = true
                displayView.displayLayer.flushAndRemoveImage()
            }
            let par = pixelBuffer.size
            let sar = pixelBuffer.aspectRatio
            let size: CGSize
            if options.display != .plane {
                size = KSOptions.sceneSize
            } else if let dar = options.customizeDar(sar: sar, par: par) {
                size = CGSize(width: par.width, height: par.width * dar.height / dar.width)
            } else {
                size = CGSize(width: par.width, height: par.height * sar.height / sar.width)
            }
            checkFormatDescription(pixelBuffer: pixelBuffer)
            guard isCurrent() else {
                completion(.discarded)
                return
            }
            metalView.draw(pixelBuffer: pixelBuffer, frame: frame, display: options.display, size: size,
                           acquire: acquireMetalDrawable, isCurrent: isCurrent) { [weak self] result in
                guard result == .presented, let self else {
                    completion(result)
                    return
                }
                completion(self.publishFrame(pixelBuffer))
            }
        }
    }

    private func publishFrame(_ pixelBuffer: PixelBufferProtocol, commit: () -> Bool = { true }) -> VideoSubmissionResult {
        invalidation.withLockUnchecked { invalidated in
            guard !invalidated, commit() else { return .discarded }
            self.pixelBuffer = pixelBuffer
            return .presented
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
}

class MetalView: UIView {
    private static let fallbackColorSpace = CGColorSpace(name: CGColorSpace.sRGB)
    private let render: MetalRender
    private let invalidation: OSAllocatedUnfairLock<Bool>
    private(set) var acquiringDrawable = false
    private weak var pendingClearLayer: CAMetalLayer?
    private var clearGeneration = 0
    var clearPending: Bool {
        guard let pendingClearLayer else { return false }
        return pendingClearLayer === metalLayer
    }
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

    init(invalidation: OSAllocatedUnfairLock<Bool> = OSAllocatedUnfairLock(initialState: false)) {
        self.invalidation = invalidation
        render = MetalRender(invalidation: invalidation)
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

    func cancelPendingClear() {
        pendingClearLayer = nil
        clearGeneration &+= 1
    }

    func clear(acquire: @escaping (CAMetalLayer) -> CAMetalDrawable? = { $0.nextDrawable() }) {
        // Hide the last image immediately, including when drawable
        // acquisition fails and there will be no more display ticks.
        isHidden = true
        guard let metalLayer, metalLayer.device != nil else { return }
        pendingClearLayer = metalLayer
        guard !acquiringDrawable, metalLayer.drawableSize.width >= 1, metalLayer.drawableSize.height >= 1 else { return }
        requestDrawable(from: metalLayer, acquire: acquire) { _ in }
    }

    func draw(pixelBuffer: PixelBufferProtocol, frame: VideoVTBFrame, display: DisplayEnum, size: CGSize,
              acquire: @escaping (CAMetalLayer) -> CAMetalDrawable?,
              isCurrent: @escaping @MainActor () -> Bool,
              completion: @escaping @MainActor (VideoSubmissionResult) -> Void) {
        guard let metalLayer, metalLayer.device != nil,
              size.width.isFinite, size.height.isFinite, size.width >= 1, size.height >= 1 else {
            completion(.discarded)
            return
        }
        guard !acquiringDrawable else {
            completion(.backpressure)
            return
        }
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
        requestDrawable(from: metalLayer, acquire: acquire) { [weak self] drawable in
            guard let self, isCurrent() else {
                completion(.discarded)
                return
            }
            guard let drawable else {
                completion(.backpressure)
                return
            }
            let presented = self.render.draw(pixelBuffer: pixelBuffer, display: display, drawable: drawable)
            if presented {
                self.isHidden = false
            }
            completion(presented ? .presented : .discarded)
        }
    }

    // nextDrawable can wait for the GPU's drawable pool. Keep one acquisition
    // in flight, then validate and submit on main alongside flush and playback.
    private func requestDrawable(from layer: CAMetalLayer,
                                 acquire: @escaping (CAMetalLayer) -> CAMetalDrawable?,
                                 completion: @escaping @MainActor (CAMetalDrawable?) -> Void) {
        acquiringDrawable = true
        let clearGeneration = self.clearGeneration
        DispatchQueue.global(qos: .userInteractive).async { [weak self] in
            autoreleasepool {
                let drawable = acquire(layer)
                DispatchQueue.main.async { [weak self] in
                    guard let self else {
                        completion(nil)
                        return
                    }
                    self.acquiringDrawable = false
                    guard self.clearGeneration == clearGeneration, !self.invalidation.withLock({ $0 }) else {
                        completion(nil)
                        return
                    }
                    if self.clearPending, self.pendingClearLayer === layer {
                        // Keep the layer hidden and service the clear on the
                        // next available drawable before drawing a new frame.
                        if let drawable, self.render.clear(drawable: drawable) {
                            self.pendingClearLayer = nil
                        }
                        completion(nil)
                    } else {
                        completion(self.metalLayer === layer ? drawable : nil)
                    }
                }
            }
        }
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

    func enqueue(imageBuffer: CVPixelBuffer, formatDescription: CMVideoFormatDescription, time: CMTime,
                 isReady: (AVSampleBufferDisplayLayer) -> Bool,
                 commit: (AVSampleBufferDisplayLayer, CMSampleBuffer) -> VideoSubmissionResult) -> VideoSubmissionResult {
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
        guard isReady(displayLayer) else {
            if let timebase = displayLayer.controlTimebase {
                KSLog("[video] AVSampleBufferDisplayLayer not readyForMoreMediaData. video time \(time), controlTime \(CMTimebaseGetTime(timebase))")
            }
            return .backpressure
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
            return commit(displayLayer, sampleBuffer)
        }
        return .discarded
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
