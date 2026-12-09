//
//  KSSubtitle.swift
//  Pods
//
//  Created by kintan on 2017/4/2.
//
//

import CoreFoundation
import CoreGraphics
import Foundation
import SwiftUI

public class SubtitlePart: CustomStringConvertible, Identifiable {
    public var start: TimeInterval
    public var end: TimeInterval
    public var origin: CGPoint = .zero
    /// Bounding rectangle of `image` in top-left subtitle canvas coordinates.
    public var imageRect: CGRect?
    /// Authored subtitle canvas dimensions (e.g. `AVCodecContext` width x height), when known.
    public var canvasSize: CGSize?
    public let text: NSAttributedString?
    public var image: UIImage?
    public var textPosition: TextPosition?
    public var description: String {
        "Subtile Group ==========\nstart: \(start)\nend:\(end)\ntext:\(String(describing: text))"
    }

    public convenience init(_ start: TimeInterval, _ end: TimeInterval, _ string: String) {
        var text = string
        text = text.trimmingCharacters(in: .whitespaces)
        text = text.replacingOccurrences(of: "\r", with: "")
        self.init(start, end, attributedString: NSAttributedString(string: text))
    }

    public init(_ start: TimeInterval, _ end: TimeInterval, attributedString: NSAttributedString?) {
        self.start = start
        self.end = end
        text = attributedString
    }
}

public struct TextPosition: Equatable {
    public static let defaultASSPlayRes = CGSize(width: 384, height: 288)

    public var verticalAlign: VerticalAlignment = .bottom
    public var horizontalAlign: HorizontalAlignment = .center
    public var leftMargin: CGFloat = 0
    public var rightMargin: CGFloat = 0
    public var verticalMargin: CGFloat = 10
    /// Authored ASS script resolution (`PlayResX` x `PlayResY`) when known.
    /// A zero component indicates that axis was not specified in `[Script Info]`.
    public var playRes: CGSize?
    /// Explicit ASS `\pos(x, y)` anchor in top-left script coordinates, when present.
    public var pos: CGPoint?
    /// ASS `[Events]` `Layer` z-order (higher layers render above lower layers).
    public var layer: Int = 0

    public init(
        verticalAlign: VerticalAlignment = .bottom,
        horizontalAlign: HorizontalAlignment = .center,
        leftMargin: CGFloat = 0,
        rightMargin: CGFloat = 0,
        verticalMargin: CGFloat = 10,
        playRes: CGSize? = nil,
        pos: CGPoint? = nil,
        layer: Int = 0
    ) {
        self.verticalAlign = verticalAlign
        self.horizontalAlign = horizontalAlign
        self.leftMargin = leftMargin
        self.rightMargin = rightMargin
        self.verticalMargin = verticalMargin
        self.playRes = playRes
        self.pos = pos
        self.layer = layer
    }

    /// Resolves omitted `PlayResX`/`PlayResY` axes following the ASS/libass rules:
    /// a single positive axis derives the other at 4:3, and omitting both defaults to `384x288`.
    public static func resolvedASSPlayRes(_ playRes: CGSize?) -> CGSize {
        let width: CGFloat
        if let rawWidth = playRes?.width, rawWidth.isFinite, rawWidth > 0 {
            width = rawWidth
        } else {
            width = 0
        }
        let height: CGFloat
        if let rawHeight = playRes?.height, rawHeight.isFinite, rawHeight > 0 {
            height = rawHeight
        } else {
            height = 0
        }
        if width > 0, height > 0 {
            return CGSize(width: width, height: height)
        } else if height > 0 {
            let derivedWidth = height * 4.0 / 3.0
            guard derivedWidth.isFinite, derivedWidth > 0 else { return defaultASSPlayRes }
            return CGSize(width: derivedWidth, height: height)
        } else if width > 0 {
            let derivedHeight = width * 3.0 / 4.0
            guard derivedHeight.isFinite, derivedHeight > 0 else { return defaultASSPlayRes }
            return CGSize(width: width, height: derivedHeight)
        }
        return defaultASSPlayRes
    }

    public var edgeInsets: EdgeInsets {
        var edgeInsets = EdgeInsets()
        if verticalAlign == .bottom {
            edgeInsets.bottom = verticalMargin.isFinite ? max(0, verticalMargin) : 0
        } else if verticalAlign == .top {
            edgeInsets.top = verticalMargin.isFinite ? max(0, verticalMargin) : 0
        }
        if horizontalAlign == .leading {
            edgeInsets.leading = leftMargin.isFinite ? max(0, leftMargin) : 0
        }
        if horizontalAlign == .trailing {
            edgeInsets.trailing = rightMargin.isFinite ? max(0, rightMargin) : 0
        }
        return edgeInsets
    }

    /// Parses ASS v4+ numpad alignment (`1`..`9`), e.g. `[V4+ Styles]` `Alignment` or `\an1`..`\an9`.
    public mutating func ass(alignment: String?) {
        switch alignment?.trimmingCharacters(in: .whitespaces) {
        case "1":
            verticalAlign = .bottom
            horizontalAlign = .leading
        case "2":
            verticalAlign = .bottom
            horizontalAlign = .center
        case "3":
            verticalAlign = .bottom
            horizontalAlign = .trailing
        case "4":
            verticalAlign = .center
            horizontalAlign = .leading
        case "5":
            verticalAlign = .center
            horizontalAlign = .center
        case "6":
            verticalAlign = .center
            horizontalAlign = .trailing
        case "7":
            verticalAlign = .top
            horizontalAlign = .leading
        case "8":
            verticalAlign = .top
            horizontalAlign = .center
        case "9":
            verticalAlign = .top
            horizontalAlign = .trailing
        default:
            break
        }
    }

    /// Parses legacy SSA v4 alignment (`1`..`3`, `5`..`7`, `9`..`11`), e.g. `[V4 Styles]` `Alignment` or `\a1`..`\a11`.
    public mutating func ssa(alignment: String?) {
        switch alignment?.trimmingCharacters(in: .whitespaces) {
        case "1":
            verticalAlign = .bottom
            horizontalAlign = .leading
        case "2":
            verticalAlign = .bottom
            horizontalAlign = .center
        case "3":
            verticalAlign = .bottom
            horizontalAlign = .trailing
        case "5":
            verticalAlign = .top
            horizontalAlign = .leading
        case "6":
            verticalAlign = .top
            horizontalAlign = .center
        case "7":
            verticalAlign = .top
            horizontalAlign = .trailing
        case "9":
            verticalAlign = .center
            horizontalAlign = .leading
        case "10":
            verticalAlign = .center
            horizontalAlign = .center
        case "11":
            verticalAlign = .center
            horizontalAlign = .trailing
        default:
            break
        }
    }
}

extension SubtitlePart: Comparable {
    public static func == (left: SubtitlePart, right: SubtitlePart) -> Bool {
        if left.start == right.start, left.end == right.end {
            return true
        } else {
            return false
        }
    }

    public static func < (left: SubtitlePart, right: SubtitlePart) -> Bool {
        if left.start < right.start {
            return true
        } else {
            return false
        }
    }
}

extension SubtitlePart: NumericComparable {
    public typealias Compare = TimeInterval
    public static func == (left: SubtitlePart, right: TimeInterval) -> Bool {
        left.start <= right && left.end >= right
    }

    public static func < (left: SubtitlePart, right: TimeInterval) -> Bool {
        left.end < right
    }
}

public protocol KSSubtitleProtocol {
    func search(for time: TimeInterval) -> [SubtitlePart]
}

public protocol SubtitleInfo: KSSubtitleProtocol, AnyObject, Hashable, Identifiable {
    var subtitleID: String { get }
    var name: String { get }
    var delay: TimeInterval { get set }
    //    var userInfo: NSMutableDictionary? { get set }
    //    var subtitleDataSouce: SubtitleDataSouce? { get set }
//    var comment: String? { get }
    var isEnabled: Bool { get set }
}

public extension SubtitleInfo {
    var id: String { subtitleID }
    func hash(into hasher: inout Hasher) {
        hasher.combine(subtitleID)
    }

    static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.subtitleID == rhs.subtitleID
    }
}

public class KSSubtitle {
    public var parts: [SubtitlePart] = [] {
        didSet {
            rebuildSearchIndex()
        }
    }

    private var prefixMaxEnd: [TimeInterval] = []
    private var blockMaxEnd: [TimeInterval] = []
    private var isSearchIndexValid = true

    public init() {}

    private func rebuildSearchIndex() {
        let count = parts.count
        prefixMaxEnd.removeAll(keepingCapacity: true)
        blockMaxEnd.removeAll(keepingCapacity: true)
        guard count > 0 else {
            isSearchIndexValid = true
            return
        }
        prefixMaxEnd.reserveCapacity(count)
        let blockCount = (count + 63) >> 6
        blockMaxEnd.reserveCapacity(blockCount)

        var previousStart = -TimeInterval.infinity
        var runningMaxEnd = -TimeInterval.infinity
        var currentBlockMax = -TimeInterval.infinity
        for i in 0 ..< count {
            let part = parts[i]
            let s = part.start
            let e = part.end
            if s.isNaN || e.isNaN || s < previousStart {
                isSearchIndexValid = false
                prefixMaxEnd.removeAll(keepingCapacity: false)
                blockMaxEnd.removeAll(keepingCapacity: false)
                return
            }
            previousStart = s
            if e > runningMaxEnd {
                runningMaxEnd = e
            }
            prefixMaxEnd.append(runningMaxEnd)
            if (i & 63) == 0 {
                currentBlockMax = e
            } else if e > currentBlockMax {
                currentBlockMax = e
            }
            if (i & 63) == 63 || i == count - 1 {
                blockMaxEnd.append(currentBlockMax)
            }
        }
        isSearchIndexValid = true
    }

    private func linearSearch(for time: TimeInterval) -> [SubtitlePart] {
        var result = [SubtitlePart]()
        for part in parts {
            if part == time {
                result.append(part)
            } else if part.start > time {
                break
            }
        }
        return result
    }
}

extension KSSubtitle: KSSubtitleProtocol {
    /// Search for target group for time in O(log N + K) via start-sorted upper
    /// bound and monotonic prefixMaxEnd lower bound + 64-cue block skip index.
    public func search(for time: TimeInterval) -> [SubtitlePart] {
        if time.isNaN || parts.isEmpty {
            return []
        }
        guard isSearchIndexValid, prefixMaxEnd.count == parts.count else {
            return linearSearch(for: time)
        }
        // Upper bound: first index where parts[i].start > time.
        var lo = 0
        var hi = parts.count
        while lo < hi {
            let mid = lo + ((hi - lo) >> 1)
            if parts[mid].start <= time {
                lo = mid + 1
            } else {
                hi = mid
            }
        }
        let upper = lo
        guard upper > 0, prefixMaxEnd[upper - 1] >= time else {
            return []
        }
        // Lower bound: first index in 0..<upper where prefixMaxEnd[i] >= time.
        lo = 0
        hi = upper
        while lo < hi {
            let mid = lo + ((hi - lo) >> 1)
            if prefixMaxEnd[mid] < time {
                lo = mid + 1
            } else {
                hi = mid
            }
        }
        var result = [SubtitlePart]()
        var i = lo
        while i < upper {
            if (i & 63) == 0, i + 64 <= upper, blockMaxEnd[i >> 6] < time {
                i += 64
                continue
            }
            let part = parts[i]
            if part.end >= time {
                result.append(part)
            }
            i += 1
        }
        return result
    }
}

public extension KSSubtitle {
    func parse(url: URL, userAgent: String? = nil, encoding: String.Encoding? = nil) async throws {
        let data = try await url.data(userAgent: userAgent)
        try parse(data: data, encoding: encoding)
    }

    func parse(data: Data, encoding: String.Encoding? = nil) throws {
        var string: String?
        let encodes = [encoding ?? String.Encoding.utf8,
                       String.Encoding(rawValue: CFStringConvertEncodingToNSStringEncoding(CFStringEncoding(CFStringEncodings.big5.rawValue))),
                       String.Encoding(rawValue: CFStringConvertEncodingToNSStringEncoding(CFStringEncoding(CFStringEncodings.GB_18030_2000.rawValue))),
                       String.Encoding.unicode]
        for encode in encodes {
            string = String(data: data, encoding: encode)
            if string != nil {
                break
            }
        }
        guard let subtitle = string else {
            throw NSError(errorCode: .subtitleUnEncoding)
        }
        let scanner = Scanner(string: subtitle)
        _ = scanner.scanCharacters(from: .controlCharacters)
        let parse = KSOptions.subtitleParses.first {
            let start = scanner.currentIndex
            let skipped = scanner.charactersToBeSkipped
            if $0.canParse(scanner: scanner) { return true }
            scanner.currentIndex = start
            scanner.charactersToBeSkipped = skipped
            return false
        }
        if let parse {
            parts = parse.parse(scanner: scanner)
            if parts.count == 0 {
                throw NSError(errorCode: .subtitleUnParse)
            }
        } else {
            throw NSError(errorCode: .subtitleFormatUnSupport)
        }
    }

//    public static func == (lhs: KSURLSubtitle, rhs: KSURLSubtitle) -> Bool {
//        lhs.url == rhs.url
//    }
}

public protocol NumericComparable {
    associatedtype Compare
    static func < (lhs: Self, rhs: Compare) -> Bool
    static func == (lhs: Self, rhs: Compare) -> Bool
}

extension Collection where Element: NumericComparable {
    func binarySearch(key: Element.Compare) -> Self.Index? {
        var lowerBound = startIndex
        var upperBound = endIndex
        while lowerBound < upperBound {
            let midIndex = index(lowerBound, offsetBy: distance(from: lowerBound, to: upperBound) / 2)
            if self[midIndex] == key {
                return midIndex
            } else if self[midIndex] < key {
                lowerBound = index(lowerBound, offsetBy: 1)
            } else {
                upperBound = midIndex
            }
        }
        return nil
    }
}
