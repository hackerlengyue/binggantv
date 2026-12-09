//
//  AppKitExtend.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//

import AppKit
import CoreMedia
import IOKit.pwr_mgt

public typealias UIApplication = NSApplication
public typealias UIWindow = NSWindow
public typealias UIViewController = NSViewController
public typealias UIColor = NSColor
public typealias UIViewContentMode = ContentMode
public typealias UIFont = NSFont
public typealias UIFontDescriptor = NSFontDescriptor
public extension UIFontDescriptor.SymbolicTraits {
    static var traitItalic = italic
    static var traitBold = bold
}

extension NSScreen {
    var scale: CGFloat {
        backingScaleFactor
    }
}

public extension NSView {
    internal var backingLayer: CALayer? {
        wantsLayer = true
        return layer
    }

    @objc internal var contentMode: UIViewContentMode {
        get {
            if let contentsGravity = backingLayer?.contentsGravity {
                switch contentsGravity {
                case .resize:
                    return .scaleToFill
                case .resizeAspect:
                    return .scaleAspectFit
                case .resizeAspectFill:
                    return .scaleAspectFill
                default:
                    return .scaleAspectFit
                }
            } else {
                return .scaleAspectFit
            }
        }
        set {
            switch newValue {
            case .scaleToFill:
                backingLayer?.contentsGravity = .resize
            case .scaleAspectFit:
                backingLayer?.contentsGravity = .resizeAspect
            case .scaleAspectFill:
                backingLayer?.contentsGravity = .resizeAspectFill
            case .center:
                backingLayer?.contentsGravity = .center
            default:
                break
            }
        }
    }

    var center: CGPoint {
        CGPoint(x: frame.midX, y: frame.midY)
    }

    var alpha: CGFloat {
        get {
            alphaValue
        }
        set {
            alphaValue = newValue
        }
    }

    internal var clipsToBounds: Bool {
        get {
            if let layer {
                return layer.masksToBounds
            } else {
                return false
            }
        }
        set {
            backingLayer?.masksToBounds = newValue
        }
    }

    class func animate(withDuration duration: TimeInterval, animations: @escaping () -> Void, completion: ((Bool) -> Void)? = nil) {
        CATransaction.begin()
        CATransaction.setAnimationDuration(duration)
        CATransaction.setCompletionBlock {
            completion?(true)
        }
        animations()
        CATransaction.commit()
    }

    class func animate(withDuration duration: TimeInterval, animations: @escaping () -> Void) {
        animate(withDuration: duration, animations: animations, completion: nil)
    }

    func layoutIfNeeded() {
        layer?.layoutIfNeeded()
    }

    func centerRotate(byDegrees: Double) {
        layer?.position = center
        layer?.anchorPoint = CGPoint(x: 0.5, y: 0.5)
        layer?.setAffineTransform(CGAffineTransform(rotationAngle: CGFloat(Double.pi * byDegrees / 180.0)))
    }
}

extension UIView {
    func image() -> UIImage? {
        guard let rep = bitmapImageRepForCachingDisplay(in: bounds) else {
            return nil
        }
        cacheDisplay(in: bounds, to: rep)
        let image = NSImage(size: bounds.size)
        image.addRepresentation(rep)
        return image
    }
}

public extension NSImage {
    convenience init(cgImage: CGImage) {
        self.init(cgImage: cgImage, size: NSSize.zero)
    }

    @available(macOS 11.0, *)
    convenience init?(systemName: String) {
        self.init(systemSymbolName: systemName, accessibilityDescription: nil)
    }
}

enum DisplaySleepAssertion {
    private static let lock = NSLock()
    private static var assertionID = IOPMAssertionID()
    private static var holders = 0

    static var isHeld: Bool {
        lock.withLock { holders > 0 }
    }

    static func acquire() -> Bool {
        lock.withLock {
            if holders == 0 {
                let result = IOPMAssertionCreateWithName(
                    kIOPMAssertionTypeNoDisplaySleep as CFString,
                    IOPMAssertionLevel(kIOPMAssertionLevelOn),
                    "KSPlayer is playing video" as CFString, &assertionID
                )
                guard result == kIOReturnSuccess else { return false }
            }
            holders += 1
            return true
        }
    }

    static func release() {
        lock.withLock {
            guard holders > 0 else { return }
            holders -= 1
            if holders == 0 {
                IOPMAssertionRelease(assertionID)
                assertionID = IOPMAssertionID()
            }
        }
    }
}

public extension UIApplication {
    private static var holdsIdleTimerAssertion = false

    static var isIdleTimerDisabled: Bool {
        get { DisplaySleepAssertion.isHeld }
        set {
            if newValue, !holdsIdleTimerAssertion {
                holdsIdleTimerAssertion = DisplaySleepAssertion.acquire()
            } else if !newValue, holdsIdleTimerAssertion {
                holdsIdleTimerAssertion = false
                DisplaySleepAssertion.release()
            }
        }
    }

    var isIdleTimerDisabled: Bool {
        get { UIApplication.isIdleTimerDisabled }
        set { UIApplication.isIdleTimerDisabled = newValue }
    }
}

@objc public enum ContentMode: Int {
    case scaleToFill

    case scaleAspectFit // contents scaled to fit with fixed aspect. remainder is transparent

    case scaleAspectFill // contents scaled to fill with fixed aspect. some portion of content may be clipped.

    case redraw // redraw on bounds change (calls -setNeedsDisplay)

    case center // contents remain same size. positioned adjusted.

    case top

    case bottom

    case left

    case right

    case topLeft

    case topRight

    case bottomLeft

    case bottomRight
}
