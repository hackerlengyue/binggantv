import AppKit
import AVFoundation
import AVKit
import Combine
import CoreImage
import CoreMedia
import Darwin
import Foundation
import ImageIO
import KSPlayer
import SwiftUI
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

func clampedRate(_ rate: Double) -> Double {
    guard rate.isFinite, rate > 0 else { return 1.0 }
    return max(0.25, min(4.0, rate))
}

func clampedVolume(_ volume: Double) -> Double {
    guard volume.isFinite else { return 1.0 }
    return max(0.0, min(2.0, volume))
}

/// clampedZoom keeps the free zoom inside the engine's supported 50%-300%.
func clampedZoom(_ zoom: Double) -> Double {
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
    private static let maxPooledLabels = 16
    private static let defaultTextFont = NSFont.systemFont(ofSize: 24, weight: .semibold)
    private static let defaultBottomInset: CGFloat = 12
    private static let defaultHorizontalInsetRatio: CGFloat = 0.03
    private static let labelVerticalGap: CGFloat = 4

    private struct TextPlacementKey: Equatable {
        let hasCustomPosition: Bool
        let layer: Int
        let verticalAlign: VerticalAlignment
        let horizontalAlign: HorizontalAlignment
        let leftMargin: CGFloat
        let rightMargin: CGFloat
        let verticalMargin: CGFloat
        let playRes: CGSize?
        let pos: CGPoint?
    }

    private struct TextGroup {
        let key: TextPlacementKey
        let textPosition: TextPosition?
        let canvasSize: CGSize?
        let attributedText: NSAttributedString
    }

    private var textLabels: [NSTextField] = []
    private var activeTextGroups: [TextGroup] = []
    private let bitmap = NSImageView()
    private var parts: [SubtitlePart] = []
    private var activeBitmapPart: SubtitlePart?
    private var videoSize: CGSize = .zero
    private var videoContentMode: UIViewContentMode = .scaleAspectFit

    override init(frame: NSRect) {
        super.init(frame: frame)
        isHidden = true
        wantsLayer = true
        layer?.masksToBounds = true
        if #available(macOS 14.0, *) {
            clipsToBounds = true
        }
        bitmap.imageScaling = .scaleProportionallyDown
        bitmap.imageAlignment = .alignBottom
        bitmap.translatesAutoresizingMaskIntoConstraints = true
        addSubview(bitmap)
        let primaryLabel = Self.makeTextLabel()
        textLabels = [primaryLabel]
        addSubview(primaryLabel)
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError("init(coder:) has not been implemented") }

    private static func makeTextLabel() -> NSTextField {
        let label = NSTextField(wrappingLabelWithString: "")
        label.alignment = .center
        label.font = defaultTextFont
        label.textColor = .white
        label.lineBreakMode = .byWordWrapping
        label.maximumNumberOfLines = 0
        label.usesSingleLineMode = false
        label.cell?.wraps = true
        label.cell?.isScrollable = false
        label.translatesAutoresizingMaskIntoConstraints = true
        label.isHidden = true
        let shadow = NSShadow()
        shadow.shadowColor = .black
        shadow.shadowBlurRadius = 3
        label.shadow = shadow
        return label
    }

    private func ensureTextLabel(at index: Int) -> NSTextField {
        while textLabels.count <= index {
            let label = Self.makeTextLabel()
            textLabels.append(label)
            addSubview(label)
        }
        return textLabels[index]
    }

    private func trimExcessLabels(keeping activeCount: Int) {
        let floor = max(1, activeCount)
        if textLabels.count > max(Self.maxPooledLabels, floor) {
            for label in textLabels[floor...] {
                label.removeFromSuperview()
            }
            textLabels.removeSubrange(floor...)
        }
        if activeCount < textLabels.count {
            for idx in activeCount ..< textLabels.count {
                let label = textLabels[idx]
                label.stringValue = ""
                label.frame = .zero
                label.isHidden = true
            }
        }
    }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }

    override func layout() {
        super.layout()
        layoutBitmap()
        layoutTextLabels()
    }

    func updateVideoPresentation(videoSize: CGSize, contentMode: UIViewContentMode) {
        let normalizedSize: CGSize
        if videoSize.width.isFinite, videoSize.height.isFinite, videoSize.width > 0, videoSize.height > 0 {
            normalizedSize = videoSize
        } else {
            normalizedSize = .zero
        }
        guard self.videoSize != normalizedSize || self.videoContentMode != contentMode else { return }
        self.videoSize = normalizedSize
        self.videoContentMode = contentMode
        layoutBitmap()
        layoutTextLabels()
    }

    static func displayedVideoRect(in bounds: CGRect, videoSize: CGSize, contentMode: UIViewContentMode) -> CGRect {
        guard bounds.width.isFinite, bounds.height.isFinite, bounds.width > 0, bounds.height > 0 else {
            return .zero
        }
        guard contentMode != .scaleToFill,
              videoSize.width.isFinite, videoSize.height.isFinite,
              videoSize.width > 0, videoSize.height > 0
        else {
            return bounds
        }
        let containerAspect = bounds.width / bounds.height
        let videoAspect = videoSize.width / videoSize.height
        guard containerAspect.isFinite, videoAspect.isFinite, videoAspect > 0 else {
            return bounds
        }
        switch contentMode {
        case .scaleAspectFill:
            if videoAspect > containerAspect {
                let width = bounds.height * videoAspect
                return CGRect(
                    x: bounds.minX + (bounds.width - width) * 0.5,
                    y: bounds.minY,
                    width: width,
                    height: bounds.height
                )
            } else {
                let height = bounds.width / videoAspect
                return CGRect(
                    x: bounds.minX,
                    y: bounds.minY + (bounds.height - height) * 0.5,
                    width: bounds.width,
                    height: height
                )
            }
        default:
            if videoAspect > containerAspect {
                let height = bounds.width / videoAspect
                return CGRect(
                    x: bounds.minX,
                    y: bounds.minY + (bounds.height - height) * 0.5,
                    width: bounds.width,
                    height: height
                )
            } else {
                let width = bounds.height * videoAspect
                return CGRect(
                    x: bounds.minX + (bounds.width - width) * 0.5,
                    y: bounds.minY,
                    width: width,
                    height: bounds.height
                )
            }
        }
    }

    static func visibleVideoRegion(
        in bounds: CGRect,
        safeAreaInsets: NSEdgeInsets = NSEdgeInsets(),
        videoSize: CGSize,
        contentMode: UIViewContentMode
    ) -> CGRect {
        guard bounds.width.isFinite, bounds.height.isFinite, bounds.width > 0, bounds.height > 0 else {
            return .zero
        }
        let videoRect = displayedVideoRect(in: bounds, videoSize: videoSize, contentMode: contentMode)
        let clippedVideoRect = videoRect.intersection(bounds)
        let visible: CGRect
        if !clippedVideoRect.isNull, !clippedVideoRect.isEmpty,
           clippedVideoRect.width > 0, clippedVideoRect.height > 0
        {
            visible = clippedVideoRect
        } else {
            visible = bounds
        }
        let insetLeft = safeAreaInsets.left.isFinite ? max(0, safeAreaInsets.left) : 0
        let insetRight = safeAreaInsets.right.isFinite ? max(0, safeAreaInsets.right) : 0
        let insetTop = safeAreaInsets.top.isFinite ? max(0, safeAreaInsets.top) : 0
        let insetBottom = safeAreaInsets.bottom.isFinite ? max(0, safeAreaInsets.bottom) : 0
        let safeBounds = CGRect(
            x: bounds.minX + insetLeft,
            y: bounds.minY + insetBottom,
            width: max(0, bounds.width - insetLeft - insetRight),
            height: max(0, bounds.height - insetTop - insetBottom)
        )
        let safeRegion = visible.intersection(safeBounds)
        if !safeRegion.isNull, !safeRegion.isEmpty, safeRegion.width > 0, safeRegion.height > 0 {
            return safeRegion
        }
        return visible
    }

    static func assCoordinateRect(
        in bounds: CGRect,
        videoSize: CGSize,
        contentMode: UIViewContentMode
    ) -> CGRect {
        guard bounds.width.isFinite, bounds.height.isFinite, bounds.width > 0, bounds.height > 0 else {
            return .zero
        }
        let videoRect = displayedVideoRect(in: bounds, videoSize: videoSize, contentMode: contentMode)
        if !videoRect.isNull, !videoRect.isEmpty, videoRect.width > 0, videoRect.height > 0 {
            return videoRect
        }
        return bounds
    }

    static func resolvedASSPlayRes(_ playRes: CGSize?) -> CGSize {
        TextPosition.resolvedASSPlayRes(playRes)
    }

    static func textAlignment(for horizontalAlign: HorizontalAlignment) -> NSTextAlignment {
        if horizontalAlign == .leading {
            return .left
        } else if horizontalAlign == .trailing {
            return .right
        } else {
            return .center
        }
    }

    private static func nonNegativeFinite(_ value: CGFloat) -> CGFloat {
        value.isFinite ? max(0, value) : 0
    }

    private static func normalizedPlayRes(_ size: CGSize?) -> CGSize? {
        guard let size else { return nil }
        let w = (size.width.isFinite && size.width > 0) ? size.width : 0
        let h = (size.height.isFinite && size.height > 0) ? size.height : 0
        return (w > 0 || h > 0) ? CGSize(width: w, height: h) : nil
    }

    private static func normalizedPoint(_ point: CGPoint?) -> CGPoint? {
        guard let point, point.x.isFinite, point.y.isFinite else { return nil }
        return point
    }

    private static func marginScale(for playRes: CGSize?, in videoRect: CGRect) -> (x: CGFloat, y: CGFloat) {
        let resolved = resolvedASSPlayRes(playRes)
        return (videoRect.width / resolved.width, videoRect.height / resolved.height)
    }

    static func textPlacement(
        textPosition: TextPosition?,
        canvasSize: CGSize? = nil,
        measuredSize: (CGFloat) -> CGSize,
        in bounds: CGRect,
        safeAreaInsets: NSEdgeInsets = NSEdgeInsets(),
        videoSize: CGSize,
        contentMode: UIViewContentMode
    ) -> (frame: CGRect, alignment: NSTextAlignment) {
        let verticalAlign = textPosition?.verticalAlign ?? .bottom
        let horizontalAlign = textPosition?.horizontalAlign ?? .center
        let alignment = textAlignment(for: horizontalAlign)

        if let pos = textPosition {
            // ASS `\pos` and margins map through the full displayed video rect
            // so safeAreaInsets and aspect-fill cropping never distort the ASS
            // coordinate grid; viewport overflow is clipped by `clipsToBounds`.
            let videoRect = assCoordinateRect(in: bounds, videoSize: videoSize, contentMode: contentMode)
            guard videoRect.width > 0, videoRect.height > 0 else {
                return (.zero, alignment)
            }
            let scale = marginScale(for: normalizedPlayRes(pos.playRes) ?? canvasSize, in: videoRect)

            if let anchor = normalizedPoint(pos.pos) {
                let anchorX = videoRect.minX + anchor.x * scale.x
                // ASS `\pos` has a top-left origin; AppKit views are bottom-left Y-up.
                let anchorY = videoRect.maxY - anchor.y * scale.y
                // Measure at unconstrained intrinsic width so explicit `\pos` cues
                // preserve authored line breaks without wrapping at `videoRect.width`
                // or snapping back into the viewport; `clipsToBounds` clips overflow.
                let rawSize = measuredSize(.greatestFiniteMagnitude)
                let width = rawSize.width.isFinite ? max(0, ceil(rawSize.width)) : 0
                let height = rawSize.height.isFinite ? max(0, ceil(rawSize.height)) : 0

                let rawX: CGFloat
                if horizontalAlign == .leading {
                    rawX = anchorX
                } else if horizontalAlign == .trailing {
                    rawX = anchorX - width
                } else {
                    rawX = anchorX - width * 0.5
                }
                let rawY: CGFloat
                if verticalAlign == .top {
                    rawY = anchorY - height
                } else if verticalAlign == .bottom {
                    rawY = anchorY
                } else {
                    rawY = anchorY - height * 0.5
                }
                return (CGRect(x: rawX, y: rawY, width: width, height: height), alignment)
            }

            let minReadableWidth = min(videoRect.width, 32)
            var leftInset = nonNegativeFinite(pos.leftMargin) * scale.x
            var rightInset = nonNegativeFinite(pos.rightMargin) * scale.x
            let verticalInset = nonNegativeFinite(pos.verticalMargin) * scale.y

            let maxHorizontalInsets = max(0, videoRect.width - minReadableWidth)
            let totalHorizontal = leftInset + rightInset
            if totalHorizontal > maxHorizontalInsets, totalHorizontal > 0 {
                let ratio = maxHorizontalInsets / totalHorizontal
                leftInset *= ratio
                rightInset *= ratio
            }

            let contentMinX = videoRect.minX + leftInset
            let contentMaxX = videoRect.maxX - rightInset
            let availableWidth = max(0, contentMaxX - contentMinX)
            let rawSize = measuredSize(availableWidth)
            let width = min(availableWidth, rawSize.width.isFinite ? max(0, ceil(rawSize.width)) : 0)
            let height = rawSize.height.isFinite ? max(0, ceil(rawSize.height)) : 0

            let rawX: CGFloat
            if horizontalAlign == .leading {
                rawX = contentMinX
            } else if horizontalAlign == .trailing {
                rawX = contentMaxX - width
            } else {
                rawX = contentMinX + (availableWidth - width) * 0.5
            }
            // Preserve the scaled ASS vertical margin verbatim and let
            // `clipsToBounds` clip any vertical overflow past the viewport.
            let rawY: CGFloat
            if verticalAlign == .top {
                rawY = videoRect.maxY - verticalInset - height
            } else if verticalAlign == .bottom {
                rawY = videoRect.minY + verticalInset
            } else {
                rawY = videoRect.minY + (videoRect.height - height) * 0.5
            }
            let x = min(max(videoRect.minX, videoRect.maxX - width), max(videoRect.minX, rawX))
            return (CGRect(x: x, y: rawY, width: width, height: height), alignment)
        }

        // Plain non-ASS subtitles (e.g. SRT / MOV_TEXT / plain CEA-608) stay
        // inside the visible, safe-area-inset video region.
        let region = visibleVideoRegion(
            in: bounds,
            safeAreaInsets: safeAreaInsets,
            videoSize: videoSize,
            contentMode: contentMode
        )
        guard region.width > 0, region.height > 0 else {
            return (.zero, alignment)
        }

        let minReadableWidth = min(region.width, 32)
        var leftInset = region.width * defaultHorizontalInsetRatio
        var rightInset = region.width * defaultHorizontalInsetRatio
        let verticalInset = min(defaultBottomInset, region.height * 0.25)

        let maxHorizontalInsets = max(0, region.width - minReadableWidth)
        let totalHorizontal = leftInset + rightInset
        if totalHorizontal > maxHorizontalInsets, totalHorizontal > 0 {
            let ratio = maxHorizontalInsets / totalHorizontal
            leftInset *= ratio
            rightInset *= ratio
        }

        let contentMinX = region.minX + leftInset
        let contentMaxX = region.maxX - rightInset
        let availableWidth = max(0, contentMaxX - contentMinX)
        let rawSize = measuredSize(availableWidth)
        let width = min(availableWidth, rawSize.width.isFinite ? max(0, ceil(rawSize.width)) : 0)
        let height = min(region.height, rawSize.height.isFinite ? max(0, ceil(rawSize.height)) : 0)

        let rawX = contentMinX + (availableWidth - width) * 0.5
        let clampedVertical = min(verticalInset, max(0, region.height - height))
        let rawY = region.minY + clampedVertical
        let x = min(max(region.minX, region.maxX - width), max(region.minX, rawX))
        let y = min(max(region.minY, region.maxY - height), max(region.minY, rawY))
        return (CGRect(x: x, y: y, width: width, height: height), alignment)
    }

    static func bitmapPlacement(
        imageRect: CGRect?,
        canvasSize: CGSize?,
        in bounds: CGRect,
        videoSize: CGSize,
        contentMode: UIViewContentMode,
        bottomInset: CGFloat = 12
    ) -> (frame: CGRect, placed: Bool) {
        let videoRect = displayedVideoRect(in: bounds, videoSize: videoSize, contentMode: contentMode)
        guard videoRect.width > 0, videoRect.height > 0 else {
            return (.zero, false)
        }
        // Fallback bitmap cues (missing or degenerate placement/canvas metadata)
        // anchor to the visible portion of the displayed video so Aspect Fill
        // cropping never pushes them below the viewport bounds. Authored canvas
        // coordinates below continue to map against the full uncropped videoRect.
        let clippedVideoRect = videoRect.intersection(bounds)
        let fallbackRegion: CGRect
        if !clippedVideoRect.isNull, !clippedVideoRect.isEmpty,
           clippedVideoRect.width > 0, clippedVideoRect.height > 0
        {
            fallbackRegion = clippedVideoRect
        } else {
            fallbackRegion = bounds
        }
        let inset = min(bottomInset, max(0, fallbackRegion.height * 0.25))
        let fallbackFrame = CGRect(
            x: fallbackRegion.minX,
            y: fallbackRegion.minY + inset,
            width: fallbackRegion.width,
            height: max(0, fallbackRegion.height - inset)
        )
        guard let rect = imageRect,
              rect.origin.x.isFinite, rect.origin.y.isFinite,
              rect.width.isFinite, rect.height.isFinite,
              rect.width > 0, rect.height > 0,
              rect.origin.x >= 0, rect.origin.y >= 0
        else {
            return (fallbackFrame, false)
        }
        let resolvedCanvas: CGSize?
        if let canvasSize,
           canvasSize.width.isFinite, canvasSize.height.isFinite,
           canvasSize.width > 0, canvasSize.height > 0
        {
            resolvedCanvas = canvasSize
        } else if videoSize.width.isFinite, videoSize.height.isFinite,
                  videoSize.width > 0, videoSize.height > 0
        {
            resolvedCanvas = videoSize
        } else {
            resolvedCanvas = nil
        }
        guard let baseCanvas = resolvedCanvas else {
            return (fallbackFrame, false)
        }
        if rect.maxX > baseCanvas.width * 2 || rect.maxY > baseCanvas.height * 2 {
            return (fallbackFrame, false)
        }
        let effectiveCanvas = CGSize(
            width: max(baseCanvas.width, rect.maxX),
            height: max(baseCanvas.height, rect.maxY)
        )
        let scaleX = videoRect.width / effectiveCanvas.width
        let scaleY = videoRect.height / effectiveCanvas.height
        let width = rect.width * scaleX
        let height = rect.height * scaleY
        // Subtitle canvas coordinates have a top-left origin; AppKit views are bottom-left Y-up.
        let x = videoRect.minX + rect.origin.x * scaleX
        let y = videoRect.maxY - (rect.origin.y + rect.height) * scaleY
        let mapped = CGRect(x: x, y: y, width: width, height: height)
        guard mapped.origin.x.isFinite, mapped.origin.y.isFinite,
              mapped.width.isFinite, mapped.height.isFinite,
              mapped.width > 0, mapped.height > 0
        else {
            return (fallbackFrame, false)
        }
        return (mapped, true)
    }

    private func layoutBitmap() {
        guard let part = activeBitmapPart, part.image != nil else {
            bitmap.frame = .zero
            return
        }
        let placement = Self.bitmapPlacement(
            imageRect: part.imageRect,
            canvasSize: part.canvasSize,
            in: bounds,
            videoSize: videoSize,
            contentMode: videoContentMode
        )
        if placement.placed {
            bitmap.imageScaling = .scaleAxesIndependently
            bitmap.imageAlignment = .alignCenter
        } else {
            bitmap.imageScaling = .scaleProportionallyDown
            bitmap.imageAlignment = .alignBottom
        }
        bitmap.frame = placement.frame
    }

    private static func placementKey(for part: SubtitlePart) -> TextPlacementKey {
        if let pos = part.textPosition {
            return TextPlacementKey(
                hasCustomPosition: true,
                layer: pos.layer,
                verticalAlign: pos.verticalAlign,
                horizontalAlign: pos.horizontalAlign,
                leftMargin: nonNegativeFinite(pos.leftMargin),
                rightMargin: nonNegativeFinite(pos.rightMargin),
                verticalMargin: nonNegativeFinite(pos.verticalMargin),
                playRes: resolvedASSPlayRes(normalizedPlayRes(pos.playRes) ?? part.canvasSize),
                pos: normalizedPoint(pos.pos)
            )
        }
        return TextPlacementKey(
            hasCustomPosition: false,
            layer: 0,
            verticalAlign: .bottom,
            horizontalAlign: .center,
            leftMargin: 0,
            rightMargin: 0,
            verticalMargin: defaultBottomInset,
            playRes: nil,
            pos: nil
        )
    }

    private static func buildTextGroups(from visible: [SubtitlePart]) -> [TextGroup] {
        struct PendingGroup {
            let key: TextPlacementKey
            let textPosition: TextPosition?
            let canvasSize: CGSize?
            let order: Int
            var lines: [NSAttributedString]
        }
        var grouped: [PendingGroup] = []
        for part in visible {
            guard let line = part.text, line.length > 0 else { continue }
            let key = placementKey(for: part)
            // Never merge explicit `\pos` cues; simultaneous anchored cues
            // (e.g. glow/shadow/sign overlays at the same spot) must stay
            // distinct labels rendered in ASS `Layer` order.
            if key.pos == nil, let existingIndex = grouped.firstIndex(where: { $0.key == key }) {
                grouped[existingIndex].lines.append(line)
            } else {
                grouped.append(PendingGroup(
                    key: key,
                    textPosition: part.textPosition,
                    canvasSize: part.canvasSize,
                    order: grouped.count,
                    lines: [line]
                ))
            }
        }
        let ordered = grouped.sorted { lhs, rhs in
            if lhs.key.layer != rhs.key.layer {
                return lhs.key.layer < rhs.key.layer
            }
            return lhs.order < rhs.order
        }
        return ordered.map { entry in
            let combined = NSMutableAttributedString()
            for line in entry.lines {
                if combined.length > 0 {
                    combined.append(NSAttributedString(string: "\n"))
                }
                combined.append(line)
            }
            let nsAlignment = textAlignment(for: entry.key.horizontalAlign)
            let fullRange = NSRange(location: 0, length: combined.length)
            if fullRange.length > 0 {
                combined.enumerateAttribute(.paragraphStyle, in: fullRange, options: []) { value, range, _ in
                    let style = ((value as? NSParagraphStyle)?.mutableCopy() as? NSMutableParagraphStyle)
                        ?? NSMutableParagraphStyle()
                    style.alignment = nsAlignment
                    style.lineBreakMode = .byWordWrapping
                    combined.addAttribute(.paragraphStyle, value: style, range: range)
                }
            }
            return TextGroup(
                key: entry.key,
                textPosition: entry.textPosition,
                canvasSize: entry.canvasSize,
                attributedText: combined
            )
        }
    }

    private func ensureLabelZOrder(activeCount: Int) {
        guard activeCount > 0 else { return }
        var previous: NSView = bitmap
        for index in 0 ..< activeCount {
            let label = textLabels[index]
            let prevIndex = subviews.firstIndex(where: { $0 === previous })
            let labelIndex = subviews.firstIndex(where: { $0 === label })
            if labelIndex == nil || prevIndex == nil || labelIndex! <= prevIndex! {
                addSubview(label, positioned: .above, relativeTo: previous)
            }
            previous = label
        }
    }

    private static func resolveOverlap(
        _ frame: CGRect,
        against placed: [CGRect],
        verticalAlign: VerticalAlignment,
        in region: CGRect
    ) -> CGRect {
        guard !placed.isEmpty, frame.width > 0, frame.height > 0 else { return frame }
        let minY = region.minY
        let maxY = max(region.minY, region.maxY - frame.height)

        func shiftedUp(from initial: CGRect) -> CGRect {
            var candidate = initial
            for _ in 0 ..< placed.count {
                guard let hit = placed.first(where: { candidate.intersects($0) }) else { break }
                let nextY = min(maxY, hit.maxY + labelVerticalGap)
                if nextY <= candidate.origin.y + 0.01 { break }
                candidate.origin.y = nextY
            }
            return candidate
        }

        func shiftedDown(from initial: CGRect) -> CGRect {
            var candidate = initial
            for _ in 0 ..< placed.count {
                guard let hit = placed.first(where: { candidate.intersects($0) }) else { break }
                let nextY = max(minY, hit.minY - candidate.height - labelVerticalGap)
                if nextY >= candidate.origin.y - 0.01 { break }
                candidate.origin.y = nextY
            }
            return candidate
        }

        guard placed.contains(where: { frame.intersects($0) }) else { return frame }
        if verticalAlign == .bottom {
            return shiftedUp(from: frame)
        } else if verticalAlign == .top {
            return shiftedDown(from: frame)
        } else {
            let up = shiftedUp(from: frame)
            if !placed.contains(where: { up.intersects($0) }) {
                return up
            }
            let down = shiftedDown(from: frame)
            if !placed.contains(where: { down.intersects($0) }) {
                return down
            }
            return up
        }
    }

    private func layoutTextLabels() {
        trimExcessLabels(keeping: activeTextGroups.count)
        guard !activeTextGroups.isEmpty else { return }

        let insets = safeAreaInsets
        let visibleRegion = Self.visibleVideoRegion(
            in: bounds,
            safeAreaInsets: insets,
            videoSize: videoSize,
            contentMode: videoContentMode
        )
        let assRect = Self.assCoordinateRect(
            in: bounds,
            videoSize: videoSize,
            contentMode: videoContentMode
        )
        let measureHeight = max(max(assRect.height, visibleRegion.height) * 4, 10_000)
        var placedFramesByLayer: [Int: [CGRect]] = [:]

        for index in 0 ..< activeTextGroups.count {
            _ = ensureTextLabel(at: index)
        }
        ensureLabelZOrder(activeCount: activeTextGroups.count)

        for (index, group) in activeTextGroups.enumerated() {
            let label = textLabels[index]
            label.font = Self.defaultTextFont
            label.textColor = .white
            label.alignment = Self.textAlignment(for: group.key.horizontalAlign)
            label.attributedStringValue = group.attributedText
            label.isHidden = false

            let placement = Self.textPlacement(
                textPosition: group.textPosition,
                canvasSize: group.canvasSize,
                measuredSize: { availableWidth in
                    let isUnbounded = !availableWidth.isFinite || availableWidth >= 1e9
                    if isUnbounded {
                        label.preferredMaxLayoutWidth = 0
                        return label.sizeThatFits(NSSize(width: 1_000_000, height: measureHeight))
                    }
                    label.preferredMaxLayoutWidth = availableWidth
                    return label.sizeThatFits(NSSize(width: availableWidth, height: measureHeight))
                },
                in: bounds,
                safeAreaInsets: insets,
                videoSize: videoSize,
                contentMode: videoContentMode
            )
            var frame = placement.frame
            if group.key.pos == nil {
                let overlapRegion = group.textPosition != nil ? assRect : visibleRegion
                if overlapRegion.width > 0, overlapRegion.height > 0 {
                    let placedInLayer = placedFramesByLayer[group.key.layer] ?? []
                    frame = Self.resolveOverlap(
                        frame,
                        against: placedInLayer,
                        verticalAlign: group.key.verticalAlign,
                        in: overlapRegion
                    )
                }
                if frame.width > 0, frame.height > 0 {
                    placedFramesByLayer[group.key.layer, default: []].append(frame)
                }
            }
            label.frame = frame
        }
    }

    func update(track: any SubtitleInfo, time: TimeInterval) {
        let cueTime = time - track.delay
        var visible = parts.filter { $0 == cueTime }
        for next in track.search(for: cueTime) {
            // FFmpeg emits a new picture (or an empty frame) to end an
            // open-ended bitmap cue. Finite text cues may legitimately overlap.
            visible.removeAll { $0.end == .infinity && $0.start < next.start }
            if next.text?.length ?? 0 > 0 || next.image != nil {
                if !visible.contains(where: { $0 === next }) {
                    visible.append(next)
                }
            } else {
                visible.removeAll()
            }
        }
        guard !visible.elementsEqual(parts, by: { $0 === $1 }) else { return }
        parts = visible
        activeTextGroups = Self.buildTextGroups(from: visible)
        activeBitmapPart = visible.last(where: { $0.image != nil })
        bitmap.image = activeBitmapPart?.image
        layoutBitmap()
        layoutTextLabels()
        isHidden = activeTextGroups.isEmpty && activeBitmapPart?.image == nil
    }

    func clear() {
        parts.removeAll()
        activeTextGroups.removeAll()
        activeBitmapPart = nil
        bitmap.image = nil
        bitmap.frame = .zero
        trimExcessLabels(keeping: 0)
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
    private(set) var pendingAudioTrackID: Int?
    /// User's selected audio track intent for the currently open stream.
    /// Persists across mid-stream engine cutovers (e.g. KSAVPlayer -> KSMEPlayer)
    /// and AVPlayerItem replacements, and is cleared only on full layer teardown
    /// (open / stop / close).
    private(set) var preferredAudioTrackID: Int?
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
    /// Active backend seeks (manual seeks and A-B rewinds) for the current
    /// player instance. Only decremented when each backend seek settles, or
    /// reset when the layer/engine is torn down or replaced.
    private var abLoopPendingSeekCount = 0
    /// Monotonically incremented whenever the layer or underlying player
    /// instance is replaced so stale completions cannot decrement the new
    /// barrier.
    private var seekBarrierGeneration: UInt64 = 0
    /// Timestamp when the most recent A-B rewind settled, used to enforce the
    /// 300 ms retry cooldown after settlement rather than submission.
    private var abLoopLastRewindSettledAt: TimeInterval?
    /// Bookkeeping for the AVPlayer HLS boost limitation in the snapshot.
    private var volumeBoostSupported = false

    private var pollTimer: Timer?
    var isPolling: Bool { pollTimer != nil }
    private var pollingSeek: UUID?
    private var nextListenerID: UInt64 = 1
    private var listeners: [UInt64: @Sendable (PlayerSnapshot) -> Void] = [:]
    private var closed = false
    private var chromeHidden = false
    /// enteringFullScreen bridges the gap between AppKit's
    /// willEnterFullScreenNotification (when styleMask still reports windowed)
    /// and didEnterFullScreenNotification (when .fullScreen is set), so a HUD
    /// fade triggered mid-transition cannot fade or hide the traffic lights.
    private var enteringFullScreen = false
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
        let avItemID: ObjectIdentifier?
        let videoTrackID: Int32?
        let meSubtitleTrackIDs: [Int32]
        let avAudioTrackID: Int32?
        let avAudioFormat: CMFormatDescription?
        let avSubtitleTrackID: Int32?
        let avSubtitleTrackCount: Int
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
        observeFullScreenTransitions(for: window)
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
        // object without calling close. close() removes the fullscreen
        // observers too; this covers the object being dropped without it.
        NotificationCenter.default.removeObserver(self)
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
        // Go's desktop_media_power.go is the single owner of macOS display
        // wake locks. A layer-owned assertion would be double-acquired and
        // leak NoDisplaySleep while the window is ordered out.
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
        performSeek(posSec: posSec, trackInFlightSeek: true, onComplete: nil)
    }

    private func performSeek(
        posSec: Double,
        trackInFlightSeek: Bool,
        onComplete: ((Bool) -> Void)?
    ) {
        guard !closed, posSec.isFinite, let layer = playerLayer else {
            onComplete?(false)
            return
        }
        embeddedSubtitles.clear()
        let target = max(0, posSec)
        // A seek issued while the engine sits in "ready" (a resume or restart
        // requested before the first frame) must keep playing. Reading only the
        // transient state auto-paused playback in exactly that window.
        let shouldAutoPlay = desiredPlaying || stateString == "playing" || stateString == "buffering"
        let seek = UUID()
        pollingSeek = seek
        let barrierGeneration = seekBarrierGeneration
        if trackInFlightSeek {
            abLoopPendingSeekCount += 1
        }
        var settledInFlight = false
        startPolling()
        layer.seek(time: target, autoPlay: shouldAutoPlay) { [weak self, weak layer] finished in
            DispatchQueue.main.async {
                if trackInFlightSeek, !settledInFlight {
                    settledInFlight = true
                    if let self, self.seekBarrierGeneration == barrierGeneration {
                        self.abLoopPendingSeekCount = max(0, self.abLoopPendingSeekCount - 1)
                    }
                }
                defer { onComplete?(finished) }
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
        updatePanelPiPVideoSize()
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
        // dereference a freed AVStream*, so defer selection until readyToPlay.
        guard !closed else { return }
        preferredAudioTrackID = trackID
        if let av = playerLayer?.player as? KSAVPlayer {
            bindAVPlayerTracksReady(av)
        }
        guard let player = playerLayer?.player, player.isReadyToPlay else {
            pendingAudioTrackID = trackID
            return
        }
        if applyAudioTrackSelection(trackID: trackID, on: player, emitSnapshot: true) {
            pendingAudioTrackID = nil
        } else {
            pendingAudioTrackID = trackID
        }
    }

    @discardableResult
    private func applyAudioTrackSelection(
        trackID: Int,
        on player: MediaPlayerProtocol,
        emitSnapshot shouldEmit: Bool
    ) -> Bool {
        let tracks = player.tracks(mediaType: .audio)
        if let target = tracks.first(where: { Int($0.trackID) == trackID }) {
            if let avPlayer = player as? KSAVPlayer {
                guard avPlayer.selectTrackIfCurrent(target) else {
                    return false
                }
            } else {
                player.select(track: target)
            }
            invalidateTrackCache()
            if shouldEmit {
                emitSnapshot()
            }
            return true
        }
        return false
    }

    func selectSubtitleTrack(trackID: Int) {
        if trackID < 0 {
            selectedEmbeddedTrack = nil
            embeddedSubtitles.clear()
        }
        guard !closed, let player = playerLayer?.player else { return }
        if let avPlayer = player as? KSAVPlayer {
            // Source-scoped selection records the intent immediately even if
            // `tracks(mediaType: .subtitle)` is temporarily empty while
            // `configureSubtitleTracks` is running.
            if trackID < 0 {
                avPlayer.selectSubtitleOff()
            } else {
                avPlayer.selectSubtitle(trackID: Int32(clamping: trackID))
            }
            invalidateTrackCache()
            emitSnapshot()
            return
        }
        guard player.isReadyToPlay else { return }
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
        updateEmbeddedSubtitleVideoPresentation()
        embeddedSubtitles.update(track: track, time: time)
    }

    private func updateEmbeddedSubtitleVideoPresentation() {
        guard let player = playerLayer?.player else {
            embeddedSubtitles.updateVideoPresentation(videoSize: .zero, contentMode: .scaleAspectFit)
            return
        }
        var size: CGSize = .zero
        if player.isReadyToPlay {
            if let me = player as? KSMEPlayer, let pb = me.videoOutput?.pixelBuffer, pb.width > 0, pb.height > 0 {
                var liveWidth = Double(pb.width)
                let sar = pb.aspectRatio
                if sar.width > 0, sar.height > 0, sar.width != sar.height {
                    liveWidth = liveWidth * Double(sar.width) / Double(sar.height)
                }
                if liveWidth.isFinite, liveWidth > 0 {
                    size = CGSize(width: liveWidth, height: Double(pb.height))
                }
            }
            if size == .zero {
                let natural = player.naturalSize
                if natural.width.isFinite, natural.height.isFinite, natural.width > 0, natural.height > 0 {
                    size = natural
                }
            }
        }
        if videoRotateDeg == 90 || videoRotateDeg == 270, size.width > 0, size.height > 0 {
            size = CGSize(width: size.height, height: size.width)
        }
        embeddedSubtitles.updateVideoPresentation(videoSize: size, contentMode: player.contentMode)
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
        updatePanelPiPVideoSize()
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
        abLoopLastRewindSettledAt = nil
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

    struct VideoViewportLayout: Equatable {
        /// Upright display box inside the container (inline view or PiP content view).
        let targetFrame: CGRect
        /// Unrotated `videoHostView` frame (swapped around `targetFrame`'s center
        /// for 90°/270° rotation so a single layer transform lands on `targetFrame`).
        let hostFrame: CGRect
        /// Renderer `UIViewContentMode` applied inside `hostFrame`.
        let contentMode: UIViewContentMode
    }

    static func forcedDisplayAspect(for aspectMode: Int) -> CGFloat? {
        switch aspectMode {
        case 1:
            return 16.0 / 9.0
        case 3:
            return 4.0 / 3.0
        default:
            return nil
        }
    }

    /// Preferred screen-space aspect size for the PiP window. Forced ratios
    /// (16:9, 4:3) describe the upright output box and are never swapped by
    /// quarter-turn rotation; natural ratios follow the rotated video size.
    static func preferredPiPDisplaySize(naturalSize: CGSize, aspectMode: Int, rotateDeg: Int) -> CGSize {
        switch aspectMode {
        case 1:
            return CGSize(width: 16, height: 9)
        case 3:
            return CGSize(width: 4, height: 3)
        default:
            let normalizedDeg = normalizedRotation(rotateDeg)
            if normalizedDeg == 90 || normalizedDeg == 270 {
                return CGSize(width: naturalSize.height, height: naturalSize.width)
            }
            return naturalSize
        }
    }

    /// Unified viewport layout shared identically by inline and PiP windows.
    /// Applies rotation once to `hostFrame` and preserves Auto (fit) vs Cover
    /// (fill) vs forced aspect (`16:9` / `4:3`) across both hosts.
    static func videoViewportLayout(
        containerBounds: CGRect,
        naturalSize: CGSize,
        aspectMode: Int,
        rotateDeg: Int
    ) -> VideoViewportLayout {
        let targetFrame: CGRect
        if containerBounds.width > 0, containerBounds.height > 0,
           let ratio = forcedDisplayAspect(for: aspectMode)
        {
            var w = containerBounds.width
            var h = w / ratio
            if h > containerBounds.height {
                h = containerBounds.height
                w = h * ratio
            }
            targetFrame = CGRect(
                x: containerBounds.minX + (containerBounds.width - w) * 0.5,
                y: containerBounds.minY + (containerBounds.height - h) * 0.5,
                width: w,
                height: h
            )
        } else {
            targetFrame = containerBounds
        }

        // A 90°/270° layer rotates its own frame, so swap the host's width and
        // height around `targetFrame`'s center: the unrotated host matches the
        // pre-rotation video coordinates and the single layer rotation lands
        // cleanly on `targetFrame`.
        let normalizedDeg = normalizedRotation(rotateDeg)
        let hostFrame: CGRect
        if normalizedDeg == 90 || normalizedDeg == 270, targetFrame.width > 0, targetFrame.height > 0 {
            let cx = targetFrame.midX
            let cy = targetFrame.midY
            let w = targetFrame.height
            let h = targetFrame.width
            hostFrame = CGRect(x: cx - w * 0.5, y: cy - h * 0.5, width: w, height: h)
        } else {
            hostFrame = targetFrame
        }

        let contentMode: UIViewContentMode
        switch aspectMode {
        case 2: // cover / fill
            contentMode = .scaleAspectFill
        case 1, 3: // 16:9 or 4:3 forced frame box
            contentMode = .scaleToFill
        default: // 0 = auto / contain; absorb tiny <=2.5% H.264 macroblock padding (e.g. 960x544 / 1920x1088)
            if hostFrame.width > 0, hostFrame.height > 0,
               naturalSize.width.isFinite, naturalSize.height.isFinite,
               naturalSize.width > 0, naturalSize.height > 0
            {
                let viewRatio = hostFrame.width / hostFrame.height
                let videoRatio = naturalSize.width / naturalSize.height
                let diff = abs(viewRatio - videoRatio) / max(viewRatio, videoRatio)
                contentMode = (diff <= 0.025) ? .scaleAspectFill : .scaleAspectFit
            } else {
                contentMode = .scaleAspectFit
            }
        }

        return VideoViewportLayout(targetFrame: targetFrame, hostFrame: hostFrame, contentMode: contentMode)
    }

    private func updatePanelPiPVideoSize() {
        guard let panel = pipPanel, let player = playerLayer?.player as? KSMEPlayer,
              let naturalSize = panelPiPVideoSize(for: player) else { return }
        panel.updateVideoSize(Self.preferredPiPDisplaySize(
            naturalSize: naturalSize,
            aspectMode: aspectMode,
            rotateDeg: videoRotateDeg
        ))
    }

    private func startPanelPiP(player: KSMEPlayer) throws {
        guard let size = panelPiPVideoSize(for: player), let view = player.videoOutput, let screen = window?.screen else {
            throw ApplePlayerBridgeError.pipUnavailable
        }
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        let effectiveSize = Self.preferredPiPDisplaySize(
            naturalSize: size,
            aspectMode: aspectMode,
            rotateDeg: videoRotateDeg
        )
        let panel = PictureInPicturePanel(
            hostView: videoHostView,
            videoView: view,
            subtitleView: embeddedSubtitles,
            videoSize: effectiveSize,
            screen: screen,
            onLayout: { [weak self] in
                self?.layoutVideoHost()
            },
            onTogglePlayback: { [weak self] in
                guard let self, let layer = self.playerLayer else { return }
                // Route through play()/pause() so `desiredPlaying` follows what the
                // user asked for from the PiP window too, not just the main HUD.
                if layer.player.isPlaying {
                    self.pause()
                } else {
                    self.play()
                }
            },
            onDismiss: { [weak self] restore in
                self?.finishPanelPiP(restore: restore)
            }
        )
        pipPanel = panel
        layoutVideoHost()
        applyVideoFilters()
        panel.updatePlayback(isPlaying: player.isPlaying)
        panel.orderFrontRegardless()
        CATransaction.commit()
    }

    private func reattachVideoHostInline() {
        if videoHostView.superview !== self {
            videoHostView.removeFromSuperview()
            videoHostView.translatesAutoresizingMaskIntoConstraints = true
            videoHostView.autoresizingMask = []
            let above = embeddedSubtitles.superview === self ? embeddedSubtitles : nil
            addSubview(videoHostView, positioned: .below, relativeTo: above)
        }
    }

    private func finishPanelPiP(restore: Bool) {
        guard let panel = pipPanel else { return }
        pipPanel = nil
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        embeddedSubtitles.removeFromSuperview()
        reattachVideoHostInline()
        if !closed, playerLayer?.player.view === panel.videoView {
            attachCurrentPlayerView()
            applyVideoFilters()
            // A paused renderer keeps its last frame. Fit that frame to the
            // inline viewport before AppKit shows the restored window.
            panel.videoView.layoutSubtreeIfNeeded()
        } else {
            panel.videoView.removeFromSuperview()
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
        let setAlphaImmediate: (CGFloat) -> Void = { value in
            // Override any active animator() fade with a zero-duration group so
            // an in-flight fade-out cannot continue pulling alpha to zero.
            NSAnimationContext.runAnimationGroup { ctx in
                ctx.duration = 0
                for kind in buttons {
                    win.standardWindowButton(kind)?.animator().alphaValue = value
                }
            }
            for kind in buttons {
                win.standardWindowButton(kind)?.alphaValue = value
            }
        }
        let setAlpha: (CGFloat) -> Void = { value in
            for kind in buttons {
                win.standardWindowButton(kind)?.alphaValue = value
            }
        }

        chromeGeneration += 1
        let generation = chromeGeneration

        // macOS reparents the standard buttons into the fullscreen title bar
        // and reveals them itself when the pointer reaches the top edge.
        // Hiding or fading them with the HUD (including during the entry
        // transition after willEnterFullScreen, before .fullScreen is set)
        // would leave that bar blank, with no close, minimize or
        // exit-fullscreen control, so AppKit owns them throughout fullscreen.
        if win.styleMask.contains(.fullScreen) || enteringFullScreen {
            setAlphaImmediate(1)
            setHidden(false)
            return
        }

        guard animated else {
            setAlphaImmediate(hidden ? 0 : 1)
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
                    // A fade-in or fullscreen entry started meanwhile bumped
                    // the generation or set enteringFullScreen; never hide
                    // fullscreen traffic lights.
                    guard let self, self.chromeGeneration == generation else { return }
                    if win.styleMask.contains(.fullScreen) || self.enteringFullScreen {
                        setAlphaImmediate(1)
                        setHidden(false)
                        return
                    }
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

    /// observeFullScreenTransitions follows the host window's native fullscreen
    /// transitions. AppKit reparents the standard buttons into the fullscreen
    /// title bar, and a fade that hid them with the HUD would leave that bar
    /// with no close, minimize or exit-fullscreen control.
    private func observeFullScreenTransitions(for win: NSWindow?) {
        removeFullScreenTransitions()
        guard let win else { return }
        let center = NotificationCenter.default
        center.addObserver(
            self, selector: #selector(applePlayerWindowWillEnterFullScreen(_:)),
            name: NSWindow.willEnterFullScreenNotification, object: win)
        center.addObserver(
            self, selector: #selector(applePlayerWindowDidEnterFullScreen(_:)),
            name: NSWindow.didEnterFullScreenNotification, object: win)
        center.addObserver(
            self, selector: #selector(applePlayerWindowWillExitFullScreen(_:)),
            name: NSWindow.willExitFullScreenNotification, object: win)
        center.addObserver(
            self, selector: #selector(applePlayerWindowDidExitFullScreen(_:)),
            name: NSWindow.didExitFullScreenNotification, object: win)
    }

    @objc private func applePlayerWindowWillEnterFullScreen(_ note: Notification) {
        guard let win = note.object as? NSWindow, win === window else { return }
        enteringFullScreen = true
        settleFullScreenChrome(for: win)
    }

    @objc private func applePlayerWindowDidEnterFullScreen(_ note: Notification) {
        guard let win = note.object as? NSWindow, win === window else { return }
        enteringFullScreen = false
        settleFullScreenChrome(for: win)
    }

    @objc private func applePlayerWindowWillExitFullScreen(_ note: Notification) {
        guard let win = note.object as? NSWindow, win === window else { return }
        enteringFullScreen = false
        settleFullScreenChrome(for: win)
    }

    @objc private func applePlayerWindowDidExitFullScreen(_ note: Notification) {
        guard let win = note.object as? NSWindow, win === window else { return }
        enteringFullScreen = false
        settleFullScreenChrome(for: win)
    }

    /// settleFullScreenChrome shows the standard buttons as the window enters
    /// or leaves native fullscreen. The HUD reappears on both transitions, and
    /// the next setChromeHidden re-hides the buttons if it is still hidden, so
    /// recording the visible state keeps that later hide from being
    /// deduplicated away.
    private func settleFullScreenChrome(for win: NSWindow) {
        chromeHidden = false
        applyChromeVisibility(to: win, hidden: false, animated: false)
    }

    private func removeFullScreenTransitions() {
        enteringFullScreen = false
        let center = NotificationCenter.default
        center.removeObserver(self, name: NSWindow.willEnterFullScreenNotification, object: nil)
        center.removeObserver(self, name: NSWindow.didEnterFullScreenNotification, object: nil)
        center.removeObserver(self, name: NSWindow.willExitFullScreenNotification, object: nil)
        center.removeObserver(self, name: NSWindow.didExitFullScreenNotification, object: nil)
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
            // The thumbnail wait aborts on cancellation; report that rather
            // than a misleading "no decoded frame" error.
            try Task.checkCancellation()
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
        try writeScreenshotPNG(cgImage: cgImage, to: outputPath, createParent: createParent) { source, destination in
            try FileManager.default.linkItem(at: source, to: destination)
        }
    }

    nonisolated static func writeScreenshotPNG(
        cgImage: CGImage,
        to outputPath: String,
        createParent: Bool = true,
        linkItem: (URL, URL) throws -> Void
    ) throws {
        try writeScreenshotPNG(
            cgImage: cgImage,
            to: outputPath,
            createParent: createParent,
            linkItem: linkItem,
            renameExclusive: defaultRenameExclusive,
            onBeforeDirectWrite: nil
        )
    }

    nonisolated static func writeScreenshotPNG(
        cgImage: CGImage,
        to outputPath: String,
        createParent: Bool = true,
        linkItem: (URL, URL) throws -> Void,
        renameExclusive: (Int32, String, Int32, String) -> Int32,
        statStageDir: (Int32, UnsafeMutablePointer<stat>) -> Int32 = { Darwin.fstat($0, $1) },
        verifyStageDirPrivate: (Int32) -> Bool = defaultStageDirIsStrictlyPrivate,
        onBeforeDirectWrite: ((URL) throws -> Void)? = nil
    ) throws {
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
        try publishScreenshotFile(
            from: tmpURL,
            to: destURL,
            linkItem: linkItem,
            renameExclusive: renameExclusive,
            statStageDir: statStageDir,
            verifyStageDirPrivate: verifyStageDirPrivate,
            onBeforeDirectWrite: onBeforeDirectWrite
        )
    }

    nonisolated static func defaultRenameExclusive(
        sourceDirFD: Int32,
        sourceName: String,
        destDirFD: Int32,
        destName: String
    ) -> Int32 {
        Darwin.renameatx_np(sourceDirFD, sourceName, destDirFD, destName, UInt32(RENAME_EXCL)) == 0 ? 0 : errno
    }

    /// Returns true only when mount flags indicate a local volume that enforces
    /// POSIX ownership (`MNT_LOCAL` set and `MNT_IGNORE_OWNERSHIP` / `noowners`
    /// unset). Volumes mounted with `noowners` treat any local user as the
    /// directory's owner despite mode `0700`, so staging falls back to `O_EXCL`.
    nonisolated static func stageDirMountFlagsAllowPrivateStaging(_ flags: UInt32) -> Bool {
        (flags & UInt32(MNT_LOCAL)) != 0 && (flags & UInt32(MNT_IGNORE_OWNERSHIP)) == 0
    }

    /// Verifies that an owner-matched `0700` staging directory resides on a
    /// local ownership-enforcing filesystem (`MNT_LOCAL`, not `noowners`) and
    /// carries no extended ACL entries (such as inherited `directory_inherit`
    /// ACEs granting non-owners search, add-file, or delete-child access
    /// despite mode `0700`). Returns `false` whenever strict privacy cannot be
    /// proven (any ACL entry, any non-`ENOENT` ACL error such as
    /// `ENOTSUP`/`EACCES`, non-local mount, or `MNT_IGNORE_OWNERSHIP`).
    nonisolated static func defaultStageDirIsStrictlyPrivate(fd: Int32) -> Bool {
        var fs = statfs()
        guard Darwin.fstatfs(fd, &fs) == 0,
              stageDirMountFlagsAllowPrivateStaging(fs.f_flags)
        else {
            return false
        }
        errno = 0
        if let acl = Darwin.acl_get_fd_np(fd, ACL_TYPE_EXTENDED) {
            defer { _ = Darwin.acl_free(UnsafeMutableRawPointer(acl)) }
            var entry: acl_entry_t?
            return Darwin.acl_get_entry(acl, ACL_FIRST_ENTRY.rawValue, &entry) != 0
        }
        return errno == ENOENT
    }

    /// Publishes the staged PNG into `destURL` without clobbering an existing
    /// file or following symlinks. On volumes without hard links (e.g. exFAT,
    /// FAT32, SMB/network mounts), stages a complete PNG inside an FD-pinned
    /// private `0700` sibling directory (verified local, owner-only, and free
    /// of extended ACLs) and atomically publishes it via
    /// `renameatx_np(..., RENAME_EXCL)` so no partial PNG is ever visible at
    /// `destURL` and a parent-directory symlink swap cannot redirect rename or
    /// cleanup; falls back to direct `O_CREAT | O_EXCL | O_NOFOLLOW` copy
    /// (without path-based unlink on failure) whenever the volume lacks
    /// `RENAME_EXCL` or strict staging privacy cannot be established.
    nonisolated static func publishScreenshotFile(
        from sourceURL: URL,
        to destURL: URL,
        linkItem: (URL, URL) throws -> Void = { try FileManager.default.linkItem(at: $0, to: $1) },
        renameExclusive: (Int32, String, Int32, String) -> Int32 = defaultRenameExclusive,
        statStageDir: (Int32, UnsafeMutablePointer<stat>) -> Int32 = { Darwin.fstat($0, $1) },
        verifyStageDirPrivate: (Int32) -> Bool = defaultStageDirIsStrictlyPrivate,
        onBeforeDirectWrite: ((URL) throws -> Void)? = nil
    ) throws {
        try Task.checkCancellation()
        do {
            try linkItem(sourceURL, destURL)
            return
        } catch {
            guard isHardLinkUnsupportedError(error) else {
                throw error
            }
        }
        if try publishScreenshotViaRenameExcl(
            from: sourceURL,
            to: destURL,
            renameExclusive: renameExclusive,
            statStageDir: statStageDir,
            verifyStageDirPrivate: verifyStageDirPrivate
        ) {
            return
        }
        try copyScreenshotFileExclusively(
            from: sourceURL,
            to: destURL,
            onBeforeWrite: onBeforeDirectWrite
        )
    }

    private nonisolated static func isHardLinkUnsupportedError(_ error: Error) -> Bool {
        var current: NSError? = error as NSError
        var depth = 0
        while let ns = current, depth < 6 {
            if ns.domain == NSPOSIXErrorDomain {
                let code = Int32(ns.code)
                if code == EEXIST { return false }
                if code == ENOTSUP || code == EOPNOTSUPP || code == EXDEV || code == EPERM || code == ENOSYS {
                    return true
                }
            } else if ns.domain == NSCocoaErrorDomain {
                if ns.code == NSFileWriteFileExistsError { return false }
                if ns.code == NSFeatureUnsupportedError { return true }
            }
            current = ns.userInfo[NSUnderlyingErrorKey] as? NSError
            depth += 1
        }
        return false
    }

    private nonisolated static func posixError(_ code: Int32, path: String? = nil) -> NSError {
        var userInfo: [String: Any] = [
            NSLocalizedDescriptionKey: String(cString: strerror(code)),
        ]
        if let path {
            userInfo[NSFilePathErrorKey] = path
        }
        return NSError(domain: NSPOSIXErrorDomain, code: Int(code), userInfo: userInfo)
    }

    private nonisolated static func copyFileContents(
        from srcFD: Int32,
        sourcePath: String,
        to dstFD: Int32,
        destPath: String
    ) throws {
        var buffer = [UInt8](repeating: 0, count: 65536)
        while true {
            try Task.checkCancellation()
            let bytesRead = buffer.withUnsafeMutableBytes { raw -> Int in
                guard let base = raw.baseAddress else { return 0 }
                while true {
                    let n = Darwin.read(srcFD, base, raw.count)
                    if n < 0 && errno == EINTR { continue }
                    return n
                }
            }
            if bytesRead == 0 {
                break
            }
            if bytesRead < 0 {
                throw posixError(errno, path: sourcePath)
            }
            try buffer.withUnsafeBytes { raw in
                guard let base = raw.baseAddress else { return }
                var offset = 0
                while offset < bytesRead {
                    try Task.checkCancellation()
                    let written = Darwin.write(dstFD, base.advanced(by: offset), bytesRead - offset)
                    if written < 0 {
                        if errno == EINTR { continue }
                        throw posixError(errno, path: destPath)
                    }
                    offset += written
                }
            }
        }
        if Darwin.fsync(dstFD) != 0 {
            let err = errno
            if err != EINVAL && err != ENOTSUP && err != EOPNOTSUPP {
                throw posixError(err, path: destPath)
            }
        }
    }

    /// Stages a complete PNG inside an FD-pinned private `0700` sibling
    /// directory in `destURL`'s parent directory and atomically publishes it
    /// via `renameatx_np(..., RENAME_EXCL)`. Because every operation after
    /// `openat(..., O_NOFOLLOW)` is anchored to `stageDirFD` and `destDirFD`,
    /// replacing the staging directory entry with a symlink in a non-sticky
    /// parent cannot redirect staging, publish, or cleanup. Returns `true` on
    /// publish, `false` when the filesystem does not support `RENAME_EXCL`,
    /// and throws on `EEXIST` or any other failure.
    private nonisolated static func publishScreenshotViaRenameExcl(
        from sourceURL: URL,
        to destURL: URL,
        renameExclusive: (Int32, String, Int32, String) -> Int32,
        statStageDir: (Int32, UnsafeMutablePointer<stat>) -> Int32 = { Darwin.fstat($0, $1) },
        verifyStageDirPrivate: (Int32) -> Bool = defaultStageDirIsStrictlyPrivate
    ) throws -> Bool {
        try Task.checkCancellation()
        let destDirURL = destURL.deletingLastPathComponent()
        let destFileName = destURL.lastPathComponent
        guard !destFileName.isEmpty, destFileName != ".", destFileName != ".." else {
            throw posixError(EINVAL, path: destURL.path)
        }

        let srcFD = Darwin.open(sourceURL.path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC)
        guard srcFD >= 0 else {
            throw posixError(errno, path: sourceURL.path)
        }
        defer { _ = Darwin.close(srcFD) }

        let destDirFD = Darwin.open(destDirURL.path, O_RDONLY | O_DIRECTORY | O_CLOEXEC)
        guard destDirFD >= 0 else {
            throw posixError(errno, path: destDirURL.path)
        }
        defer { _ = Darwin.close(destDirFD) }

        let stageDirName = ".kankan-tmp-\(UUID().uuidString)"
        let stageDirPath = destDirURL.appendingPathComponent(stageDirName).path
        try Task.checkCancellation()
        guard Darwin.mkdirat(destDirFD, stageDirName, mode_t(0o700)) == 0 else {
            throw posixError(errno, path: stageDirPath)
        }

        let stageDirFD = Darwin.openat(destDirFD, stageDirName, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
        guard stageDirFD >= 0 else {
            let err = errno
            _ = Darwin.unlinkat(destDirFD, stageDirName, AT_REMOVEDIR)
            throw posixError(err, path: stageDirPath)
        }
        var stageStat = stat()
        guard statStageDir(stageDirFD, &stageStat) == 0 else {
            let err = errno
            _ = Darwin.close(stageDirFD)
            throw posixError(err, path: stageDirPath)
        }
        guard stageStat.st_uid == Darwin.geteuid() else {
            // Another user replaced `stageDirName` with their own directory
            // between `mkdirat` and `openat`: refuse without unlinking it.
            _ = Darwin.close(stageDirFD)
            throw posixError(EPERM, path: stageDirPath)
        }
        guard (stageStat.st_mode & mode_t(0o077)) == 0,
              verifyStageDirPrivate(stageDirFD)
        else {
            // The filesystem ignored `0700` (e.g. FAT32/exFAT), is non-local,
            // carries an inherited/extended ACL, or ACL privacy cannot be
            // proven: remove our empty dir and fall back to direct `O_EXCL`.
            _ = Darwin.close(stageDirFD)
            _ = Darwin.unlinkat(destDirFD, stageDirName, AT_REMOVEDIR)
            return false
        }
        let stagedFileName = "frame.png"
        let stagedFilePath = destDirURL.appendingPathComponent(stageDirName).appendingPathComponent(stagedFileName).path
        var createdTemp = false
        var renamed = false
        defer {
            if createdTemp, !renamed {
                _ = Darwin.unlinkat(stageDirFD, stagedFileName, 0)
            }
            _ = Darwin.close(stageDirFD)
            _ = Darwin.unlinkat(destDirFD, stageDirName, AT_REMOVEDIR)
        }

        try Task.checkCancellation()
        let tmpFD = Darwin.openat(
            stageDirFD,
            stagedFileName,
            O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC,
            mode_t(0o644)
        )
        guard tmpFD >= 0 else {
            throw posixError(errno, path: stagedFilePath)
        }
        createdTemp = true
        var tmpOpen = true
        defer {
            if tmpOpen {
                _ = Darwin.close(tmpFD)
            }
        }

        try copyFileContents(from: srcFD, sourcePath: sourceURL.path, to: tmpFD, destPath: stagedFilePath)
        try Task.checkCancellation()
        tmpOpen = false
        if Darwin.close(tmpFD) != 0 {
            throw posixError(errno, path: stagedFilePath)
        }
        try Task.checkCancellation()
        let err = renameExclusive(stageDirFD, stagedFileName, destDirFD, destFileName)
        if err == 0 {
            renamed = true
            return true
        }
        if err == ENOTSUP || err == EOPNOTSUPP || err == ENOSYS || err == EINVAL {
            return false
        }
        throw posixError(err, path: destURL.path)
    }

    private nonisolated static func copyScreenshotFileExclusively(
        from sourceURL: URL,
        to destURL: URL,
        onBeforeWrite: ((URL) throws -> Void)? = nil
    ) throws {
        try Task.checkCancellation()
        let srcFD = Darwin.open(sourceURL.path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC)
        guard srcFD >= 0 else {
            throw posixError(errno, path: sourceURL.path)
        }
        defer { _ = Darwin.close(srcFD) }

        try Task.checkCancellation()
        let dstFD = Darwin.open(destURL.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, mode_t(0o644))
        guard dstFD >= 0 else {
            throw posixError(errno, path: destURL.path)
        }
        var dstOpen = true
        defer {
            // Never unlink `destURL` by path on failure or cancellation:
            // check-then-unlink in a shared directory has a TOCTOU gap that
            // could delete a replacement file or symlink created by another
            // process. Closing `dstFD` and propagating the error is strictly
            // safer on the rare fallback volumes lacking both hard links and
            // `RENAME_EXCL`.
            if dstOpen {
                _ = Darwin.close(dstFD)
            }
        }

        try onBeforeWrite?(destURL)
        try copyFileContents(from: srcFD, sourcePath: sourceURL.path, to: dstFD, destPath: destURL.path)
        try Task.checkCancellation()
        dstOpen = false
        if Darwin.close(dstFD) != 0 {
            throw posixError(errno, path: destURL.path)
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
        removeFullScreenTransitions()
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
        let options = ApplePlaybackOptions(preferredDPI: req.preferredDPI, lowMemoryProfile: req.lowMemoryProfile)
        options.automaticWindowResize = false
        options.registerRemoteControll = false
        options.hardwareDecode = req.hardwareDecode
        options.isSecondOpen = req.secondOpen
        if req.secondOpen, !url.isFileURL {
            // Fast-start demuxer probe budget for network streams: 1 MB / 0.6 s
            // and 4-frame fps probing keep avformat_find_stream_info snappy on
            // standard IPTV/HLS streams. MEPlayerItem automatically retries once
            // with 16 MB / 3.0 s if any video stream lacks codec parameters.
            // Leave AVFMT_FLAG_NOBUFFER off so probed packets stay in FFmpeg's
            // packet_buffer for immediate IDR decode.
            options.probesize = 1_000_000
            options.maxAnalyzeDuration = 600_000
            options.nobuffer = false
            options.formatContextOptions["fpsprobesize"] = 4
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
        // Leave AVPlayerItem.preferredForwardBufferDuration at 0 (automatic
        // AVFoundation ABR read-ahead) by default; under the low-memory profile
        // cap to 3.0 s (or 1.0 s when secondOpen is also active so split-screen
        // startup does not hoard 3.0 s upfront).
        if req.lowMemoryProfile {
            options.avPlayerForwardBufferDuration = req.secondOpen ? 1.0 : 3.0
        } else {
            options.avPlayerForwardBufferDuration = 0
        }
        if req.liveStream {
            options.explicitLiveStream = true
            options.isLiveStream = true
        }
        if req.lowMemoryProfile {
            options.maxBufferDuration = min(options.maxBufferDuration, 4.0)
            options.preferredForwardBufferDuration = min(options.preferredForwardBufferDuration, options.maxBufferDuration)
            let cappedProbesize = min(options.probesize ?? 2_000_000, 2_000_000)
            options.probesize = cappedProbesize
            options.formatContextOptions["probesize"] = Int(cappedProbesize)
            options.decoderOptions["threads"] = "2"
        }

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
        reattachVideoHostInline()
        embeddedSubtitles.removeFromSuperview()
        observePipState()
        guard let player = playerLayer?.player else {
            for sub in videoHostView.subviews {
                sub.removeFromSuperview()
            }
            attachedPlayerID = nil
            return
        }
        attachedPlayerID = ObjectIdentifier(player as AnyObject)
        guard let view = player.view else {
            for sub in videoHostView.subviews {
                sub.removeFromSuperview()
            }
            return
        }
        for sub in videoHostView.subviews where sub !== view {
            sub.removeFromSuperview()
        }
        // Autoresizing mask avoids running the AutoLayout constraint solver on
        // every pixel of live macOS window resize (60-120 Hz).
        view.translatesAutoresizingMaskIntoConstraints = true
        view.autoresizingMask = [.width, .height]
        view.frame = videoHostView.bounds
        if view.superview !== videoHostView {
            view.removeFromSuperview()
            videoHostView.addSubview(view)
        }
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
            bindAVPlayerTracksReady(av)
        } else {
            player.playbackVolume = hardware
        }
    }

    private func bindAVPlayerTracksReady(_ av: KSAVPlayer) {
        guard av.onTracksReady == nil else { return }
        av.onTracksReady = { [weak self, weak av] in
            guard let self, let av, (self.playerLayer?.player as? KSAVPlayer) === av else { return }
            if let pendingID = self.pendingAudioTrackID {
                if self.applyAudioTrackSelection(trackID: pendingID, on: av, emitSnapshot: true) {
                    self.pendingAudioTrackID = nil
                }
            } else if let preferredID = self.preferredAudioTrackID {
                let tracks = av.tracks(mediaType: .audio)
                if let target = tracks.first(where: { Int($0.trackID) == preferredID }), !target.isEnabled {
                    _ = self.applyAudioTrackSelection(trackID: preferredID, on: av, emitSnapshot: true)
                }
            }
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
        let inPiP = pipPanel?.contentView != nil && videoHostView.superview === pipPanel?.contentView
        let containerBounds = (inPiP ? pipPanel?.contentView?.bounds : bounds) ?? bounds
        // naturalSize is backed by AVStream fields that MEPlayerItem is still
        // filling in on its open thread until readyToPlay: reading it early
        // races that write and can yield garbage or infinity.
        let naturalSize = player.isReadyToPlay ? player.naturalSize : .zero
        let layout = Self.videoViewportLayout(
            containerBounds: containerBounds,
            naturalSize: naturalSize,
            aspectMode: aspectMode,
            rotateDeg: videoRotateDeg
        )
        if player.contentMode != layout.contentMode {
            player.contentMode = layout.contentMode
        }
    }

    private func layoutVideoHost() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        defer { CATransaction.commit() }
        let inPiP = pipPanel?.contentView != nil && videoHostView.superview === pipPanel?.contentView
        let containerBounds = (inPiP ? pipPanel?.contentView?.bounds : bounds) ?? bounds
        let naturalSize = (playerLayer?.player.isReadyToPlay == true) ? (playerLayer?.player.naturalSize ?? .zero) : .zero
        let layout = Self.videoViewportLayout(
            containerBounds: containerBounds,
            naturalSize: naturalSize,
            aspectMode: aspectMode,
            rotateDeg: videoRotateDeg
        )
        let subtitleHost: NSView? = inPiP ? pipPanel?.contentView : self
        if let subtitleHost, embeddedSubtitles.superview === subtitleHost,
           embeddedSubtitles.frame != layout.targetFrame
        {
            embeddedSubtitles.frame = layout.targetFrame
        }
        if videoHostView.frame != layout.hostFrame {
            videoHostView.frame = layout.hostFrame
        }
        if let view = playerLayer?.player.view, view.superview === videoHostView, view.frame != videoHostView.bounds {
            view.frame = videoHostView.bounds
        }
        applyVideoLayerTransform()
        if let player = playerLayer?.player, player.contentMode != layout.contentMode {
            player.contentMode = layout.contentMode
        }
        updateEmbeddedSubtitleVideoPresentation()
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
                    settledAt: { CACurrentMediaTime() },
                    seekTo: { [weak self] target, completion in
                        self?.performSeek(posSec: target, trackInFlightSeek: false, onComplete: completion)
                    }
                )
            }
        }
        RunLoop.main.add(timer, forMode: .common)
        abLoopTimer = timer
    }

    func stepABLoop(position: Double, now: TimeInterval, seekTo: (Double) -> Void) {
        stepABLoop(position: position, now: now, settledAt: { now }) { target, completion in
            seekTo(target)
            completion(true)
        }
    }

    func stepABLoop(
        position: Double,
        now: TimeInterval,
        settledAt: @escaping () -> TimeInterval = { CACurrentMediaTime() },
        seekTo: (Double, @escaping (Bool) -> Void) -> Void
    ) {
        guard abLoopB > abLoopA, abLoopA >= 0, stateString == "playing", let layer = playerLayer else {
            updateABLoopTimer()
            return
        }
        // Keep the A-B timer gated until every in-flight backend seek (manual
        // seek or earlier A-B rewind) has actually settled.
        guard abLoopPendingSeekCount == 0, layer.player.playbackState != .seeking else { return }
        guard position.isFinite, position >= abLoopB else { return }
        // Throttle retries to 300 ms AFTER the previous rewind settled so a
        // slow failing seek never triggers an immediate retry on the next tick.
        if let lastSettledAt = abLoopLastRewindSettledAt, now - lastSettledAt < 0.3 {
            return
        }
        let barrierGeneration = seekBarrierGeneration
        abLoopPendingSeekCount += 1
        var settled = false
        seekTo(abLoopA) { [weak self] _ in
            guard !settled else { return }
            settled = true
            guard let self, self.seekBarrierGeneration == barrierGeneration else { return }
            self.abLoopPendingSeekCount = max(0, self.abLoopPendingSeekCount - 1)
            self.abLoopLastRewindSettledAt = settledAt()
        }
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
        pendingAudioTrackID = nil
        preferredAudioTrackID = nil
        embeddedSubtitles.clear()
        embeddedSubtitles.removeFromSuperview()
        desiredPlaying = false
        pollingSeek = nil
        stopPolling()
        abLoopTimer?.invalidate()
        abLoopTimer = nil
        abLoopA = -1
        abLoopB = -1
        seekBarrierGeneration &+= 1
        abLoopPendingSeekCount = 0
        abLoopLastRewindSettledAt = nil
        volumeBoostSupported = false
        pipActiveCancellable?.cancel()
        pipActiveCancellable = nil
        airPlayPicker?.player = nil
        // Detach the panel before closing it: its dismiss callback would
        // otherwise run finishPanelPiP and emit a stale snapshot for the layer
        // that is being torn down.
        if let panel = pipPanel {
            pipPanel = nil
            reattachVideoHostInline()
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
            let avItemID = avPlayer?.player.currentItem.map(ObjectIdentifier.init)
            let avAudioTracks = avPlayer?.tracks(mediaType: .audio)
            let activeAVAudio = avAudioTracks?.first(where: \.isEnabled)
            let activeAVAudioFormat = activeAVAudio?.formatDescription
            let avSubtitleTracks = avPlayer?.tracks(mediaType: .subtitle)
            let activeAVSubtitle = avSubtitleTracks?.first(where: \.isEnabled)
            let avSubtitleTrackCount = avSubtitleTracks?.count ?? 0
            let meSubtitleTracks = mePlayer?.tracks(mediaType: .subtitle)
            let meSubtitleTrackIDs = meSubtitleTracks?.map(\.trackID) ?? []
            let meta: CachedTrackMetadata
            if let existing = cachedTrackMetadata, existing.playerID == playerID,
               existing.generation == trackCacheGeneration, existing.avItemID == avItemID,
               existing.videoTrackID == activeVideo?.trackID,
               existing.meSubtitleTrackIDs == meSubtitleTrackIDs,
               existing.avAudioTrackID == activeAVAudio?.trackID, existing.avAudioFormat == activeAVAudioFormat,
               existing.avSubtitleTrackID == activeAVSubtitle?.trackID,
               existing.avSubtitleTrackCount == avSubtitleTrackCount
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

                let rawSubtitleTracks = avSubtitleTracks ?? meSubtitleTracks ?? player.tracks(mediaType: .subtitle)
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
                    avItemID: avItemID,
                    videoTrackID: activeVideo?.trackID,
                    meSubtitleTrackIDs: meSubtitleTrackIDs,
                    avAudioTrackID: activeAVAudio?.trackID,
                    avAudioFormat: activeAVAudioFormat,
                    avSubtitleTrackID: activeAVSubtitle?.trackID,
                    avSubtitleTrackCount: avSubtitleTrackCount,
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
    private let lowMemoryProfile: Bool

    init(preferredDPI: String, lowMemoryProfile: Bool = false) {
        self.lowMemoryProfile = lowMemoryProfile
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
        if lowMemoryProfile {
            return min(4, super.videoFrameMaxCount(fps: fps, naturalSize: naturalSize, isLive: isLive))
        }
        return isLive ? 12 : super.videoFrameMaxCount(fps: fps, naturalSize: naturalSize, isLive: isLive)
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
            seekBarrierGeneration &+= 1
            abLoopPendingSeekCount = 0
            abLoopLastRewindSettledAt = nil
            selectedEmbeddedTrack = nil
            embeddedSubtitles.clear()
            invalidateTrackCache()
            // Preserve the user's selected audio track across mid-stream engine
            // cutover (e.g. KSAVPlayer -> KSMEPlayer) so the replacement engine
            // applies it as soon as it becomes ready.
            if pendingAudioTrackID == nil, let preferredID = preferredAudioTrackID {
                pendingAudioTrackID = preferredID
            }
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
            if let pendingID = pendingAudioTrackID,
               applyAudioTrackSelection(trackID: pendingID, on: layer.player, emitSnapshot: false) {
                pendingAudioTrackID = nil
            }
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
