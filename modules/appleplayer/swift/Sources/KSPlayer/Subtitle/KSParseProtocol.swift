//
//  KSParseProtocol.swift
//  KSPlayer-7de52535
//
//  Created by kintan on 2018/8/7.
//
import AppKit
import Foundation
import os
import SwiftUI
public protocol KSParseProtocol {
    func canParse(scanner: Scanner) -> Bool
    func parsePart(scanner: Scanner) -> SubtitlePart?
    func parse(scanner: Scanner) -> [SubtitlePart]
}

public extension KSOptions {
    static var subtitleParses: [KSParseProtocol] {
        [AssParse(), VTTParse(), SrtParse()]
    }
}

public extension String {}

public extension KSParseProtocol {
    func parse(scanner: Scanner) -> [SubtitlePart] {
        var groups = [SubtitlePart]()

        while !scanner.isAtEnd {
            let start = scanner.currentIndex
            if let group = parsePart(scanner: scanner) {
                groups.append(group)
            }
            guard scanner.currentIndex > start else { break }
        }
        return sortSubtitlePartsByStart(groups)
    }
}

private func sortSubtitlePartsByStart(_ groups: [SubtitlePart]) -> [SubtitlePart] {
    guard groups.count > 1 else { return groups }
    var alreadySorted = true
    var prev = groups[0].start
    for i in 1 ..< groups.count {
        let cur = groups[i].start
        if cur < prev {
            alreadySorted = false
            break
        }
        prev = cur
    }
    if alreadySorted {
        return groups
    }
    return groups.enumerated().sorted { lhs, rhs in
        if lhs.element.start != rhs.element.start {
            return lhs.element.start < rhs.element.start
        }
        return lhs.offset < rhs.offset
    }.map(\.element)
}

public class AssParse: KSParseProtocol {
    private enum Section {
        case scriptInfo
        case v4PlusStyles
        case v4Styles
        case events
        case other
    }

    private var styleMap = [String: ASSStyle]()
    private static let defaultEventKeys = ["layer", "start", "end", "style", "name", "marginl", "marginr", "marginv", "effect", "text"]
    private var eventKeys = defaultEventKeys {
        didSet { rebuildEventLayout() }
    }

    private struct EventLayout {
        var count: Int = 10
        var layer: Int? = 0
        var start: Int? = 1
        var end: Int? = 2
        var style: Int? = 3
        var marginL: Int? = 5
        var marginR: Int? = 6
        var marginV: Int? = 7
        var text: Int? = 9

        init(keys: [String]) {
            count = keys.count
            layer = nil
            start = nil
            end = nil
            style = nil
            marginL = nil
            marginR = nil
            marginV = nil
            text = nil
            for (index, key) in keys.enumerated() {
                switch key {
                case "layer": layer = index
                case "start": start = index
                case "end": end = index
                case "style": style = index
                case "marginl": marginL = index
                case "marginr": marginR = index
                case "marginv": marginV = index
                case "text": text = index
                default: break
                }
            }
        }
    }

    private var dialogueLayout = EventLayout(keys: defaultEventKeys)
    private var rectangleLayout = EventLayout(keys: ["readorder"] + defaultEventKeys.filter { $0 != "start" && $0 != "end" })
    private var playResSize: CGSize?
    private var resolvedPlayRes = TextPosition.defaultASSPlayRes

    private func rebuildEventLayout() {
        dialogueLayout = EventLayout(keys: eventKeys)
        let filtered = eventKeys.filter { $0 != "start" && $0 != "end" }
        rectangleLayout = EventLayout(keys: ["readorder"] + filtered)
    }

    public func canParse(scanner: Scanner) -> Bool {
        styleMap.removeAll()
        eventKeys = Self.defaultEventKeys
        playResSize = nil

        let wasCaseSensitive = scanner.caseSensitive
        scanner.caseSensitive = false
        defer { scanner.caseSensitive = wasCaseSensitive }

        _ = scanner.scanString("\u{FEFF}")
        guard scanner.scanString("[Script Info]") != nil else {
            return false
        }

        var section: Section = .scriptInfo
        var styleKeys: [String] = []
        var playResX: CGFloat = 0
        var playResY: CGFloat = 0
        var sawStyleFormat = false
        var sawEventFormat = false
        var sawEventLine = false

        while !scanner.isAtEnd {
            let start = scanner.currentIndex
            let line = scanner.scanSubtitleLine().trimmingCharacters(in: .whitespaces)
            guard scanner.currentIndex > start else { break }
            if line.isEmpty || line.hasPrefix(";") {
                continue
            }
            let lowercasedLine = line.lowercased()
            if line.hasPrefix("["), line.hasSuffix("]") {
                switch lowercasedLine {
                case "[script info]":
                    section = .scriptInfo
                case "[v4+ styles]":
                    section = .v4PlusStyles
                case "[v4 styles]":
                    section = .v4Styles
                case "[events]":
                    section = .events
                default:
                    section = .other
                }
                continue
            }

            switch section {
            case .scriptInfo:
                if lowercasedLine.hasPrefix("playresx:"),
                   let value = assPlayRes(String(line.dropFirst("PlayResX:".count)))
                {
                    playResX = value
                } else if lowercasedLine.hasPrefix("playresy:"),
                          let value = assPlayRes(String(line.dropFirst("PlayResY:".count)))
                {
                    playResY = value
                }
            case .v4PlusStyles, .v4Styles:
                if lowercasedLine.hasPrefix("format:") {
                    styleKeys = line.dropFirst("Format:".count).components(separatedBy: ",")
                        .map { $0.trimmingCharacters(in: .whitespaces).lowercased() }
                    if let first = styleKeys.first, !first.isEmpty {
                        sawStyleFormat = true
                    }
                } else if lowercasedLine.hasPrefix("style:") {
                    let values = line.dropFirst("Style:".count).components(separatedBy: ",")
                    var fields: [String: String] = [:]
                    for (key, value) in zip(styleKeys, values) where !key.isEmpty {
                        fields[key] = value.trimmingCharacters(in: .whitespaces)
                    }
                    guard let name = fields["name"] ?? values.first?.trimmingCharacters(in: .whitespaces), !name.isEmpty else {
                        continue
                    }
                    styleMap[name] = fields.parseASSStyle(legacySSA: section == .v4Styles)
                }
            case .events:
                if lowercasedLine.hasPrefix("format:") {
                    let keys = line.dropFirst("Format:".count).components(separatedBy: ",")
                        .map { $0.trimmingCharacters(in: .whitespaces).lowercased() }
                    guard let firstKey = keys.first, !firstKey.isEmpty else { return false }
                    eventKeys = keys
                    sawEventFormat = true
                    playResSize = TextPosition.resolvedASSPlayRes(CGSize(width: playResX, height: playResY))
                    resolvedPlayRes = playResSize ?? TextPosition.defaultASSPlayRes
                    return true
                } else if lowercasedLine.hasPrefix("dialogue:") ||
                    lowercasedLine.hasPrefix("comment:") ||
                    lowercasedLine.hasPrefix("picture:") ||
                    lowercasedLine.hasPrefix("sound:") ||
                    lowercasedLine.hasPrefix("movie:") ||
                    lowercasedLine.hasPrefix("command:")
                {
                    scanner.currentIndex = start
                    sawEventLine = true
                    playResSize = TextPosition.resolvedASSPlayRes(CGSize(width: playResX, height: playResY))
                    resolvedPlayRes = playResSize ?? TextPosition.defaultASSPlayRes
                    return true
                }
            case .other:
                continue
            }
        }
        playResSize = TextPosition.resolvedASSPlayRes(CGSize(width: playResX, height: playResY))
        resolvedPlayRes = playResSize ?? TextPosition.defaultASSPlayRes
        return sawStyleFormat || sawEventFormat || sawEventLine
    }

    private func lookupStyle(named name: String) -> ASSStyle? {
        if let exact = styleMap[name] {
            return exact
        }
        let stripped = name.hasPrefix("*") ? String(name.dropFirst()) : name
        if let exactStripped = styleMap[stripped] {
            return exactStripped
        }
        if let exactStarred = styleMap["*\(stripped)"] {
            return exactStarred
        }
        return styleMap.first { entry in
            let keyStripped = entry.key.hasPrefix("*") ? String(entry.key.dropFirst()) : entry.key
            return keyStripped.caseInsensitiveCompare(stripped) == .orderedSame
        }?.value
    }

    private func resolveStyle(named rawName: String?) -> ASSStyle? {
        if let name = rawName?.trimmingCharacters(in: .whitespaces), !name.isEmpty,
           let matched = lookupStyle(named: name)
        {
            return matched
        }
        return lookupStyle(named: "Default")
    }

    // FFmpeg ASS rectangles omit the Dialogue prefix and packet timestamps,
    // replacing Start/End with a leading ReadOrder field.
    public func parse(scanner: Scanner) -> [SubtitlePart] {
        let source = scanner.string
        var cursor = scanner.currentIndex
        var groups = [SubtitlePart]()
        while cursor < source.endIndex {
            let line = nextSubtitleLine(in: source, from: &cursor)
            if let part = parseASSLine(line) {
                groups.append(part)
            }
        }
        scanner.currentIndex = cursor
        return sortSubtitlePartsByStart(groups)
    }

    public func parsePart(scanner: Scanner) -> SubtitlePart? {
        parseASSLine(scanner.scanSubtitleLine()[...])
    }

    private func parseASSLine(_ rawLine: Substring) -> SubtitlePart? {
        var line = rawLine.drop(while: { $0.isWhitespace })
        guard !line.isEmpty else { return nil }
        let isDialogue = hasASCIIPrefixCaseInsensitive(line.utf8, "dialogue:")
        if isDialogue {
            line = line.dropFirst(9)
        } else if line.hasPrefix(";") || line.hasPrefix("[") {
            return nil
        } else if let colon = line.firstIndex(of: ":"),
                  !line[..<colon].isEmpty,
                  line[..<colon].allSatisfy({ $0.isLetter })
        {
            // `[Events]` also carries Comment/Picture/Sound/Movie/Command
            // rows. Parsed as an FFmpeg rectangle they produced a visible cue
            // at t=0; only Dialogue (and prefix-free libass rectangles) render.
            return nil
        }
        let layout = isDialogue ? dialogueLayout : rectangleLayout
        guard layout.count > 0 else { return nil }
        let values = line.split(separator: ",", maxSplits: layout.count - 1, omittingEmptySubsequences: false)
        @inline(__always)
        func field(_ index: Int?) -> Substring? {
            guard let index, index < values.count else { return nil }
            return values[index].drop(while: { $0.isWhitespace })
        }
        let start: TimeInterval
        let end: TimeInterval
        if let startField = field(layout.start), let endField = field(layout.end) {
            start = parseDurationASCII(startField.utf8) ?? String(startField).parseDuration()
            end = parseDurationASCII(endField.utf8) ?? String(endField).parseDuration()
        } else {
            if isDialogue {
                return nil
            } else {
                start = 0
                end = 0
            }
        }
        var attributes: [NSAttributedString.Key: Any]?
        var textPosition: TextPosition
        if let assStyle = resolveStyle(named: field(layout.style).map(String.init)) {
            attributes = assStyle.attrs
            textPosition = assStyle.textPosition
        } else {
            textPosition = TextPosition()
        }
        textPosition.playRes = resolvedPlayRes
        if let layerField = field(layout.layer),
           let layer = Int(trimASCIIWhitespace(layerField))
        {
            textPosition.layer = layer
        }
        if let marginL = field(layout.marginL).flatMap({ assMargin(String($0), inheritsOnZero: true) }) {
            textPosition.leftMargin = marginL
        }
        if let marginR = field(layout.marginR).flatMap({ assMargin(String($0), inheritsOnZero: true) }) {
            textPosition.rightMargin = marginR
        }
        if let marginV = field(layout.marginV).flatMap({ assMargin(String($0), inheritsOnZero: true) }) {
            textPosition.verticalMargin = marginV
        }
        guard let textField = field(layout.text) else {
            return nil
        }
        var text = String(textField)
        if text.utf8.contains(UInt8(ascii: "\\")) {
            text = text.replacingOccurrences(of: "\\N", with: "\n")
            text = text.replacingOccurrences(of: "\\n", with: "\n")
        }
        let part = SubtitlePart(start, end, attributedString: text.build(textPosition: &textPosition, attributed: attributes))
        part.textPosition = textPosition
        return part
    }
}

public struct ASSStyle {
    let attrs: [NSAttributedString.Key: Any]
    let textPosition: TextPosition
}

private func assFontSize(_ size: Double) -> CGFloat? {
    guard size.isFinite, size > 0 else { return nil }
    return CGFloat(min(256, max(6, size)))
}

private func assPlayRes(_ value: String?) -> CGFloat? {
    guard let raw = value?.trimmingCharacters(in: .whitespaces),
          let size = Double(raw),
          size.isFinite, size > 0
    else {
        return nil
    }
    return CGFloat(min(16384, max(1, size)))
}

private func assClamped(_ value: Double?, to range: ClosedRange<Double>) -> CGFloat? {
    guard let value, value.isFinite else { return nil }
    return CGFloat(min(range.upperBound, max(range.lowerBound, value)))
}

private func assMargin(_ value: String?, inheritsOnZero: Bool = false) -> CGFloat? {
    let margin = value.map { $0.trimmingCharacters(in: .whitespaces) }.flatMap(Double.init)
    if inheritsOnZero, margin == 0 { return nil }
    return assClamped(margin, to: 0 ... 4096)
}

/// ASS booleans are `0`/`1`, and some writers use `-1` for true.
private func assFlag(_ value: String?) -> Bool {
    guard let value = value?.trimmingCharacters(in: .whitespaces).lowercased() else { return false }
    return value == "1" || value == "-1" || value == "true"
}

/// ASS bold is a font weight, not the horizontal expansion the parser used to
/// set: `.expansion` stretched the glyphs instead of thickening them.
private func assBoldFont(_ font: UIFont, bold: Bool) -> UIFont {
    var traits = font.fontDescriptor.symbolicTraits
    if bold {
        traits.insert(.traitBold)
    } else {
        traits.remove(.traitBold)
    }
    let descriptor = font.fontDescriptor.withSymbolicTraits(traits)
    guard let resolved = UIFont(descriptor: descriptor, size: font.pointSize) else {
        return bold ? UIFont.boldSystemFont(ofSize: font.pointSize) : UIFont.systemFont(ofSize: font.pointSize)
    }
    return resolved
}

// swiftlint:disable cyclomatic_complexity
extension String {
    func build(textPosition: inout TextPosition, attributed: [NSAttributedString.Key: Any]? = nil) -> NSAttributedString {
        let lineCodes = splitStyle()
        let attributedStr = NSMutableAttributedString()
        var attributed = attributed ?? [:]
        let baseAlignment = (textPosition.verticalAlign, textPosition.horizontalAlign)
        // Track active bold independently of the resolved font so `\fn` changes
        // preserve inherited bold from the base style or an earlier `\b1`.
        var activeBold: Bool? = ((attributed[.font] as? UIFont)?.fontDescriptor.symbolicTraits.contains(.traitBold) == true) ? true : nil
        for lineCode in lineCodes {
            attributedStr.append(
                lineCode.0.parseStyle(
                    attributes: &attributed,
                    style: lineCode.1,
                    textPosition: &textPosition,
                    baseAlignment: baseAlignment,
                    activeBold: &activeBold
                )
            )
        }
        return attributedStr
    }

    func splitStyle() -> [(String, String?)] {
        guard utf8.contains(UInt8(ascii: "{")) else {
            return isEmpty ? [] : [(self, nil)]
        }
        var result = [(String, String?)]()
        var style: String?
        var idx = startIndex
        while idx < endIndex {
            if self[idx] == "{" {
                let blockStart = index(after: idx)
                let blockEnd = self[blockStart...].firstIndex(of: "}") ?? endIndex
                let block = self[blockStart ..< blockEnd]
                idx = blockEnd < endIndex ? index(after: blockEnd) : endIndex
                // Adjacent override blocks with no text between them apply
                // together: `{\b1}{\i1}x` used to keep only the last block, so
                // its bold was lost and later blocks could also clear earlier
                // tags by replacing the style string.
                if let existing = style {
                    if !block.isEmpty {
                        style = existing + "\\" + block
                    }
                } else {
                    style = String(block)
                }
            } else {
                let textEnd = self[idx...].firstIndex(of: "{") ?? endIndex
                result.append((String(self[idx ..< textEnd]), style))
                // Attribute state carries over through `attributes`, so the
                // next block only needs its own tags; keeping them all would
                // re-parse every earlier tag for each karaoke segment.
                style = nil
                idx = textEnd
            }
        }
        if let style {
            // Trailing override blocks (e.g. `Hello{\an8}`) carry line-level tags
            // such as alignment or `\pos` even with no text following them.
            result.append(("", style))
        }
        return result
    }

    func parseStyle(attributes: inout [NSAttributedString.Key: Any], style: String?, textPosition: inout TextPosition) -> NSAttributedString {
        var activeBold: Bool? = ((attributes[.font] as? UIFont)?.fontDescriptor.symbolicTraits.contains(.traitBold) == true) ? true : nil
        return parseStyle(
            attributes: &attributes,
            style: style,
            textPosition: &textPosition,
            baseAlignment: (textPosition.verticalAlign, textPosition.horizontalAlign),
            activeBold: &activeBold
        )
    }

    private func parseStyle(
        attributes: inout [NSAttributedString.Key: Any],
        style: String?,
        textPosition: inout TextPosition,
        baseAlignment: (VerticalAlignment, HorizontalAlignment),
        activeBold: inout Bool?
    ) -> NSAttributedString {
        guard let style else {
            return NSAttributedString(string: self, attributes: attributes)
        }
        var fontName: String?
        var fontSize: CGFloat?
        var bold: Bool?
        var shadow = attributes[.shadow] as? NSShadow
        var shadowCopied = false
        func mutableShadow() -> NSShadow {
            if !shadowCopied {
                shadow = (shadow?.copy() as? NSShadow) ?? NSShadow()
                shadowCopied = true
            }
            return shadow!
        }
        for item in style.split(separator: "\\", omittingEmptySubsequences: true) {
            guard let head = item.first else { continue }
            let rest = item.dropFirst()
            // Match the whole tag name, not just its first letter: `\bord`
            // and `\blur` are not `\b` (they used to clear the bold state),
            // `\clip` is not `\c` (it cleared the colour), `\iclip` is
            // not `\i`, and `\alpha` is not `\a`.
            switch head {
            case "a":
                if rest.first == "n" {
                    let token = trimWhitespace(upToNewline(rest.dropFirst()))
                    if token == "0" {
                        textPosition.verticalAlign = baseAlignment.0
                        textPosition.horizontalAlign = baseAlignment.1
                    } else {
                        textPosition.ass(alignment: String(token))
                    }
                } else {
                    let trimmed = trimWhitespace(rest)
                    if !trimmed.isEmpty, trimmed.allSatisfy(\.isNumber) {
                        if trimmed == "0" {
                            textPosition.verticalAlign = baseAlignment.0
                            textPosition.horizontalAlign = baseAlignment.1
                        } else {
                            textPosition.ssa(alignment: String(trimmed))
                        }
                    }
                }
            case "b":
                // `\b` (bold/weight). `\bord`, `\blur` and `\be` continue with
                // a letter and are handled (ignored) elsewhere.
                if rest.isEmpty {
                    bold = true
                } else if isASSNumberStart(rest.first),
                          let weight = scanLeadingDouble(rest)
                {
                    bold = weight > 0
                }
            case "c":
                if rest.first == "&" || rest.first?.isHexDigit == true {
                    let color = trimWhitespace(upToNewline(rest))
                    attributes[.foregroundColor] = color.isEmpty ? nil : UIColor(assColor: String(color))
                }
            case "f":
                guard let second = rest.first else { break }
                let afterSecond = rest.dropFirst()
                switch second {
                case "n":
                    // Font names may contain spaces; trim only the edges.
                    let name = trimWhitespace(upToNewline(afterSecond))
                    fontName = name.isEmpty ? nil : String(name)
                case "s":
                    fontSize = scanLeadingDouble(afterSecond).flatMap(assFontSize)
                default:
                    break
                }
            case "i":
                if rest.isEmpty || isASSNumberStart(rest.first) {
                    attributes[.obliqueness] = assClamped(scanLeadingDouble(rest), to: -4 ... 4)
                }
            case "p":
                if rest.hasPrefix("os(") {
                    let afterPos = rest.dropFirst(3)
                    let payload = afterPos.firstIndex(of: ")").map { afterPos[..<$0] } ?? afterPos
                    if let comma = payload.firstIndex(of: ",") {
                        let firstPart = payload[..<comma]
                        let secondPart = payload[payload.index(after: comma)...]
                        if !secondPart.contains(","),
                           let rawX = Double(trimWhitespace(firstPart)),
                           let rawY = Double(trimWhitespace(secondPart)),
                           let x = assClamped(rawX, to: -16384 ... 16384),
                           let y = assClamped(rawY, to: -16384 ... 16384)
                        {
                            textPosition.pos = CGPoint(x: x, y: y)
                        }
                    }
                }
            case "s":
                if rest.hasPrefix("had") {
                    if let size = assClamped(scanLeadingDouble(rest.dropFirst(3)), to: 0 ... 100) {
                        let copy = mutableShadow()
                        copy.shadowOffset = CGSize(width: size, height: size)
                        copy.shadowBlurRadius = size
                        attributes[.shadow] = copy
                    }
                } else if rest.isEmpty || isASSNumberStart(rest.first) {
                    attributes[.strikethroughStyle] = scanLeadingInt(rest)
                }
            case "u":
                if rest.isEmpty || isASSNumberStart(rest.first) {
                    attributes[.underlineStyle] = scanLeadingInt(rest)
                }
            case "1", "2", "3", "4":
                if rest.first == "c" {
                    let colorString = trimWhitespace(upToNewline(rest.dropFirst()))
                    let color = colorString.isEmpty ? nil : UIColor(assColor: String(colorString))
                    if head == "1" {
                        attributes[.foregroundColor] = color
                    } else if head == "2" {
                        // Secondary karaoke fill is unused for single-pass rendering.
                    } else if head == "3" {
                        attributes[.strokeColor] = color
                    } else if head == "4" {
                        let copy = mutableShadow()
                        copy.shadowColor = color
                        attributes[.shadow] = copy
                    }
                }
            default:
                break
            }
        }
        if let bold {
            activeBold = bold
        }
        let font = attributes[.font] as? UIFont
        if let fontName {
            // `\fn` alone must still change the face, keeping the inherited
            // size and active bold state; it used to require `\fs` and drop `\b1`.
            let size = fontSize ?? font?.pointSize ?? UIFont.systemFontSize
            let effectiveBold = bold ?? activeBold
            attributes[.font] = ASSFontCache.resolveNamed(name: fontName, size: size, bold: effectiveBold)
        } else if let fontSize {
            let effectiveBold = bold ?? activeBold
            attributes[.font] = ASSFontCache.resolveResized(current: font, size: fontSize, bold: effectiveBold)
        } else if let bold {
            if let font {
                attributes[.font] = ASSFontCache.resolveBold(current: font, bold: bold)
            } else if bold {
                attributes[.font] = ASSFontCache.resolveSystemBold(size: UIFont.systemFontSize)
            }
        }
        return NSAttributedString(string: self, attributes: attributes)
    }
}

public extension [String: String] {
    func parseASSStyle() -> ASSStyle {
        parseASSStyle(legacySSA: false)
    }

    func parseASSStyle(legacySSA: Bool) -> ASSStyle {
        let fields = Dictionary(
            map { ($0.key.trimmingCharacters(in: .whitespaces).lowercased(), $0.value) },
            uniquingKeysWith: { _, latest in latest }
        )
        var attributes: [NSAttributedString.Key: Any] = [:]
        if let fontName = fields["fontname"], let fontSize = fields["fontsize"].flatMap(Double.init).flatMap(assFontSize) {
            var font = UIFont(name: fontName, size: fontSize) ?? UIFont.systemFont(ofSize: fontSize)
            if let degrees = fields["angle"].flatMap(Double.init), degrees.isFinite, degrees != 0 {
                let radians = CGFloat(degrees.truncatingRemainder(dividingBy: 360) * (.pi / 180))
                let matrix = AffineTransform(rotationByRadians: radians)
                let fontDescriptor = UIFontDescriptor(name: fontName, matrix: matrix)
                font = UIFont(descriptor: fontDescriptor, size: fontSize) ?? font
            }
            attributes[.font] = font
        }
        // 创建字体样式
        if let assColor = fields["primarycolour"] {
            attributes[.foregroundColor] = UIColor(assColor: assColor)
        }
        if assFlag(fields["bold"]) {
            // Bold is a font weight. Writing `.expansion` stretched the glyphs
            // horizontally and never made them heavier.
            if let font = attributes[.font] as? UIFont {
                attributes[.font] = assBoldFont(font, bold: true)
            } else if let fontSize = fields["fontsize"].flatMap(Double.init).flatMap(assFontSize) {
                attributes[.font] = UIFont.boldSystemFont(ofSize: fontSize)
            }
        }
        if assFlag(fields["italic"]) {
            attributes[.obliqueness] = 1
        }
        if assFlag(fields["underline"]) {
            attributes[.underlineStyle] = NSUnderlineStyle.single.rawValue
        }
        if assFlag(fields["strikeout"]) {
            attributes[.strikethroughStyle] = NSUnderlineStyle.single.rawValue
        }

//        if let scaleX = fields["scalex"].flatMap(Double.init), scaleX != 100 {
//            attributes[.expansion] = scaleX / 100.0
//        }
//        if let scaleY = fields["scaley"].flatMap(Double.init), scaleY != 100 {
//            attributes[.baselineOffset] = scaleY - 100.0
//        }

//        if let spacing = fields["spacing"].flatMap(Double.init) {
//            attributes[.kern] = CGFloat(spacing)
//        }

        if fields["borderstyle"]?.trimmingCharacters(in: .whitespaces) == "1" {
            if let strokeWidth = assClamped(fields["outline"].flatMap(Double.init), to: 0 ... 100), strokeWidth > 0 {
                attributes[.strokeWidth] = -strokeWidth
                if let assColor = fields["outlinecolour"] {
                    attributes[.strokeColor] = UIColor(assColor: assColor)
                }
            }
            if let assColor = fields["backcolour"],
               let shadowOffset = assClamped(fields["shadow"].flatMap(Double.init), to: 0 ... 100),
               shadowOffset > 0
            {
                let shadow = NSShadow()
                shadow.shadowOffset = CGSize(width: shadowOffset, height: shadowOffset)
                shadow.shadowBlurRadius = shadowOffset
                shadow.shadowColor = UIColor(assColor: assColor)
                attributes[.shadow] = shadow
            }
        }
        var textPosition = TextPosition()
        if legacySSA {
            textPosition.ssa(alignment: fields["alignment"])
        } else {
            textPosition.ass(alignment: fields["alignment"])
        }
        if let marginL = assMargin(fields["marginl"]) {
            textPosition.leftMargin = marginL
        }
        if let marginR = assMargin(fields["marginr"]) {
            textPosition.rightMargin = marginR
        }
        if let marginV = assMargin(fields["marginv"]) {
            textPosition.verticalMargin = marginV
        }
        return ASSStyle(attrs: attributes, textPosition: textPosition)
    }
    // swiftlint:enable cyclomatic_complexity
}

public class VTTParse: KSParseProtocol {
    public func canParse(scanner: Scanner) -> Bool {
        let result = scanner.scanString("WEBVTT")
        if result != nil {
            scanner.charactersToBeSkipped = nil
            _ = scanner.scanSubtitleLine()
            return true
        } else {
            return false
        }
    }

    public func parse(scanner: Scanner) -> [SubtitlePart] {
        parseTimedSubtitles(scanner: scanner, skipCommentBlocks: true)
    }

    public func parsePart(scanner: Scanner) -> SubtitlePart? {
        scanner.scanTimedSubtitle(skipCommentBlocks: true)
    }
}

public class SrtParse: KSParseProtocol {
    public func canParse(scanner: Scanner) -> Bool {
        let result = scanner.string.contains(" --> ")
        if result {
            scanner.charactersToBeSkipped = nil
        }
        return result
    }

    public func parse(scanner: Scanner) -> [SubtitlePart] {
        parseTimedSubtitles(scanner: scanner, skipCommentBlocks: false)
    }

    public func parsePart(scanner: Scanner) -> SubtitlePart? {
        scanner.scanTimedSubtitle(skipCommentBlocks: false)
    }
}

private enum ASSFontCache {
    private struct Key: Hashable {
        let isNamed: Bool
        let name: String
        let sizeBits: UInt64
        let bold: Int8
    }

    private static let lock = NSLock()
    private nonisolated(unsafe) static var entries = [Key: UIFont]()
    private static let maxEntries = 256

    static func resolveNamed(name: String, size: CGFloat, bold: Bool?) -> UIFont {
        let key = Key(isNamed: true, name: name, sizeBits: Double(size).bitPattern, bold: bold.map { $0 ? 1 : 0 } ?? -1)
        if let cached = lookup(key) {
            return cached
        }
        var resolved = UIFont(name: name, size: size) ?? UIFont.systemFont(ofSize: size)
        if let bold {
            resolved = assBoldFont(resolved, bold: bold)
        }
        store(resolved, for: key)
        return resolved
    }

    static func resolveResized(current: UIFont?, size: CGFloat, bold: Bool?) -> UIFont {
        if let current, current.fontDescriptor.matrix != nil {
            var resolved = UIFont(descriptor: current.fontDescriptor, size: size) ?? UIFont.systemFont(ofSize: size)
            if let bold {
                resolved = assBoldFont(resolved, bold: bold)
            }
            return resolved
        }
        let name = current?.fontName ?? ""
        let key = Key(isNamed: false, name: name, sizeBits: Double(size).bitPattern, bold: bold.map { $0 ? 1 : 0 } ?? -1)
        if let cached = lookup(key) {
            return cached
        }
        var resolved: UIFont
        if let current {
            resolved = UIFont(descriptor: current.fontDescriptor, size: size) ?? UIFont.systemFont(ofSize: size)
        } else {
            resolved = UIFont.systemFont(ofSize: size)
        }
        if let bold {
            resolved = assBoldFont(resolved, bold: bold)
        }
        store(resolved, for: key)
        return resolved
    }

    static func resolveBold(current: UIFont, bold: Bool) -> UIFont {
        if current.fontDescriptor.matrix != nil {
            return assBoldFont(current, bold: bold)
        }
        let key = Key(isNamed: false, name: current.fontName, sizeBits: Double(current.pointSize).bitPattern, bold: bold ? 1 : 0)
        if let cached = lookup(key) {
            return cached
        }
        let resolved = assBoldFont(current, bold: bold)
        store(resolved, for: key)
        return resolved
    }

    static func resolveSystemBold(size: CGFloat) -> UIFont {
        let key = Key(isNamed: false, name: "", sizeBits: Double(size).bitPattern, bold: 1)
        if let cached = lookup(key) {
            return cached
        }
        let resolved = UIFont.boldSystemFont(ofSize: size)
        store(resolved, for: key)
        return resolved
    }

    private static func lookup(_ key: Key) -> UIFont? {
        lock.lock()
        defer { lock.unlock() }
        return entries[key]
    }

    private static func store(_ font: UIFont, for key: Key) {
        lock.lock()
        defer { lock.unlock() }
        if entries.count >= maxEntries {
            entries.removeAll(keepingCapacity: true)
        }
        entries[key] = font
    }
}

private let subRipMarkupRegex = try! NSRegularExpression(
    pattern: #"</?(?:b|i|u|s)>|<font(?:[ \t]+[^<>\n]*)?>|</font>"#, options: .caseInsensitive
)
private let webVTTMarkupRegex = try! NSRegularExpression(
    pattern: #"</?(?:b|i|u|c|v|lang|ruby|rt)>|<(?:b|i|u|c|v|lang|ruby|rt)(?:\.[^\s.<>]+)*(?:[ \t]+[^<>\n]*)?>|<(?:[0-9]{2,}:)?[0-9]{2}:[0-9]{2}\.[0-9]{3}>"#
)

@inline(__always)
private func nextSubtitleLine(in source: String, from cursor: inout String.Index) -> Substring {
    let utf8 = source.utf8
    let start = cursor
    let end = utf8.endIndex
    var i = start
    while i < end {
        let b = utf8[i]
        if b == 0x0A || b == 0x0D {
            break
        }
        if b >= 0xC0, source[i].isNewline {
            break
        }
        utf8.formIndex(after: &i)
    }
    let line = source[start ..< i]
    if i < end {
        let b = utf8[i]
        if b == 0x0D {
            let next = utf8.index(after: i)
            if next < end, utf8[next] == 0x0A {
                cursor = utf8.index(after: next)
            } else {
                cursor = next
            }
        } else if b == 0x0A {
            cursor = utf8.index(after: i)
        } else {
            cursor = source.index(after: i)
        }
    } else {
        cursor = i
    }
    return line
}

private func parseTimedSubtitles(scanner: Scanner, skipCommentBlocks: Bool) -> [SubtitlePart] {
    let source = scanner.string
    var cursor = scanner.currentIndex
    var groups = [SubtitlePart]()
    let endIndex = source.endIndex
    while cursor < endIndex {
        let headerLine = nextSubtitleLine(in: source, from: &cursor)
        if skipCommentBlocks {
            let trimmed = trimWhitespace(headerLine)
            if trimmed == "NOTE" || trimmed.hasPrefix("NOTE ") || trimmed.hasPrefix("NOTE\t") {
                while cursor < endIndex {
                    let skipLine = nextSubtitleLine(in: source, from: &cursor)
                    if skipLine.isEmpty { break }
                }
                continue
            }
        }
        guard let arrowRange = findTimedArrow(in: headerLine) else { continue }
        let startToken = trimWhitespace(headerLine[..<arrowRange.lowerBound])
        guard startToken.utf8.contains(UInt8(ascii: ":")), startToken.first?.isNumber == true,
              let endToken = firstWhitespaceToken(in: headerLine[arrowRange.upperBound...]),
              endToken.utf8.contains(UInt8(ascii: ":")), endToken.first?.isNumber == true else { continue }

        var firstLine: Substring?
        var extraLines: [Substring]?
        while cursor < endIndex {
            let line = nextSubtitleLine(in: source, from: &cursor)
            guard !line.isEmpty else { break }
            if firstLine == nil {
                firstLine = line
            } else {
                if extraLines == nil {
                    extraLines = [firstLine!, line]
                } else {
                    extraLines!.append(line)
                }
            }
        }
        let text: String
        if let extraLines {
            text = extraLines.joined(separator: "\n")
        } else if let firstLine {
            text = String(firstLine)
        } else {
            text = ""
        }
        let plainText: String
        if text.utf8.contains(UInt8(ascii: "<")) {
            let markup = skipCommentBlocks ? webVTTMarkupRegex : subRipMarkupRegex
            let range = NSRange(text.startIndex..., in: text)
            plainText = markup.stringByReplacingMatches(in: text, range: range, withTemplate: "")
        } else {
            plainText = text
        }
        let startTime = parseDurationASCII(startToken.utf8) ?? String(startToken).parseDuration()
        let endTime = parseDurationASCII(endToken.utf8) ?? String(endToken).parseDuration()
        groups.append(SubtitlePart(startTime, endTime, attributedString: NSAttributedString(string: plainText)))
    }
    scanner.currentIndex = cursor
    return sortSubtitlePartsByStart(groups)
}

@inline(__always)
private func findTimedArrow(in slice: Substring) -> Range<String.Index>? {
    let utf8 = slice.utf8
    var i = utf8.startIndex
    let end = utf8.endIndex
    var found: Range<String.Index>?
    while i < end {
        if utf8[i] == 0x2D { // '-'
            let i1 = utf8.index(after: i)
            if i1 < end, utf8[i1] == 0x2D {
                let i2 = utf8.index(after: i1)
                if i2 < end, utf8[i2] == 0x3E { // '>'
                    let after = utf8.index(after: i2)
                    if found != nil {
                        return nil
                    }
                    found = i ..< after
                    i = after
                    continue
                }
            }
        }
        utf8.formIndex(after: &i)
    }
    return found
}

@inline(__always)
private func firstWhitespaceToken(in slice: Substring) -> Substring? {
    var start = slice.startIndex
    let end = slice.endIndex
    while start < end, slice[start].isWhitespace {
        slice.formIndex(after: &start)
    }
    guard start < end else { return nil }
    var finish = start
    while finish < end, !slice[finish].isWhitespace {
        slice.formIndex(after: &finish)
    }
    return slice[start ..< finish]
}

private extension Scanner {
    private static let subRipMarkup = try! NSRegularExpression(
        pattern: #"</?(?:b|i|u|s)>|<font(?:[ \t]+[^<>\n]*)?>|</font>"#, options: .caseInsensitive
    )
    private static let webVTTMarkup = try! NSRegularExpression(
        pattern: #"</?(?:b|i|u|c|v|lang|ruby|rt)>|<(?:b|i|u|c|v|lang|ruby|rt)(?:\.[^\s.<>]+)*(?:[ \t]+[^<>\n]*)?>|<(?:[0-9]{2,}:)?[0-9]{2}:[0-9]{2}\.[0-9]{3}>"#
    )

    /// Consume one line, including its separator, without crossing blank lines.
    func scanSubtitleLine() -> String {
        let skipped = charactersToBeSkipped
        charactersToBeSkipped = nil
        defer { charactersToBeSkipped = skipped }
        let line = scanUpToCharacters(from: .newlines) ?? ""
        if !isAtEnd, string[currentIndex].isNewline {
            currentIndex = string.index(after: currentIndex)
        }
        return line
    }

    /// Both formats allow cue identifiers before a timing line. Search by
    /// timing line so unnumbered cues and trailing metadata work as well.
    func scanTimedSubtitle(skipCommentBlocks: Bool) -> SubtitlePart? {
        let skipped = charactersToBeSkipped
        charactersToBeSkipped = nil
        defer { charactersToBeSkipped = skipped }
        while !isAtEnd {
            let start = currentIndex
            let headerLine = scanSubtitleLine()
            guard currentIndex > start else { return nil }
            if skipCommentBlocks {
                let trimmed = headerLine.trimmingCharacters(in: .whitespaces)
                if trimmed == "NOTE" || trimmed.hasPrefix("NOTE ") || trimmed.hasPrefix("NOTE\t") {
                    while !isAtEnd {
                        let skipLine = scanSubtitleLine()
                        if skipLine.isEmpty { break }
                    }
                    continue
                }
            }
            guard let arrowRange = headerLine.range(of: "-->"),
                  headerLine[arrowRange.upperBound...].range(of: "-->") == nil
            else { continue }
            let startToken = trimWhitespace(headerLine[..<arrowRange.lowerBound])
            guard startToken.utf8.contains(UInt8(ascii: ":")), startToken.first?.isNumber == true,
                  let end = headerLine[arrowRange.upperBound...].split(whereSeparator: { $0.isWhitespace }).first,
                  end.utf8.contains(UInt8(ascii: ":")), end.first?.isNumber == true else { continue }

            var lines = [String]()
            while !isAtEnd {
                let line = scanSubtitleLine()
                guard !line.isEmpty else { break }
                lines.append(line)
            }
            let text = lines.count == 1 ? lines[0] : lines.joined(separator: "\n")
            let plainText: String
            if text.utf8.contains(UInt8(ascii: "<")) {
                let markup = skipCommentBlocks ? Self.webVTTMarkup : Self.subRipMarkup
                let range = NSRange(text.startIndex..., in: text)
                plainText = markup.stringByReplacingMatches(in: text, range: range, withTemplate: "")
            } else {
                plainText = text
            }
            let startTime = parseDurationASCII(startToken.utf8) ?? String(startToken).parseDuration()
            let endTime = parseDurationASCII(end.utf8) ?? String(end).parseDuration()
            return SubtitlePart(startTime, endTime, attributedString: NSAttributedString(string: plainText))
        }
        return nil
    }
}

// MARK: - Zero-Scanner ASCII Subtitle Parsing Helpers

@inline(__always)
func parseDurationASCII<C: Collection>(_ utf8: C) -> TimeInterval? where C.Element == UInt8 {
    var i = utf8.startIndex
    let end = utf8.endIndex
    while i < end, utf8[i] == 0x20 || utf8[i] == 0x09 {
        utf8.formIndex(after: &i)
    }
    guard i < end else { return nil }

    func readInt() -> Int64? {
        var value: Int64 = 0
        var digits = 0
        while i < end {
            let b = utf8[i]
            guard b >= 0x30, b <= 0x39 else { break }
            digits += 1
            guard digits <= 9 else { return nil }
            value = value * 10 + Int64(b - 0x30)
            utf8.formIndex(after: &i)
        }
        return digits > 0 ? value : nil
    }

    guard let first = readInt(), i < end, utf8[i] == 0x3A else { return nil } // ':'
    utf8.formIndex(after: &i)
    guard let second = readInt() else { return nil }

    let hour: Int64
    let minute: Int64
    let sec: Int64
    if i < end, utf8[i] == 0x3A { // HH:MM:SS
        utf8.formIndex(after: &i)
        guard let third = readInt() else { return nil }
        hour = first
        minute = second
        sec = third
    } else { // MM:SS
        hour = 0
        minute = first
        sec = second
    }

    var fraction = 0.0
    if i < end, utf8[i] == 0x2C || utf8[i] == 0x2E { // ',' or '.'
        utf8.formIndex(after: &i)
        var fracValue: Double = 0
        var scale: Double = 1
        var digits = 0
        while i < end {
            let b = utf8[i]
            guard b >= 0x30, b <= 0x39 else { break }
            if digits < 12 {
                fracValue = fracValue * 10 + Double(b - 0x30)
                scale *= 10
            }
            digits += 1
            utf8.formIndex(after: &i)
        }
        if digits > 0 {
            fraction = fracValue / scale
        }
    }

    while i < end, utf8[i] == 0x20 || utf8[i] == 0x09 {
        utf8.formIndex(after: &i)
    }
    guard i == end else { return nil }
    let total = Double(hour) * 3600.0 + Double(minute) * 60.0 + Double(sec) + fraction
    return total.isFinite ? total : 0.0
}

@inline(__always)
func parseLeadingHexInt<C: Collection>(_ utf8: C) -> Int? where C.Element == UInt8 {
    var i = utf8.startIndex
    let end = utf8.endIndex
    while i < end {
        let b = utf8[i]
        if b == 0x20 || b == 0x09 || b == 0x0A || b == 0x0D {
            utf8.formIndex(after: &i)
        } else {
            break
        }
    }
    guard i < end else { return nil }
    var negative = false
    if utf8[i] == 0x2D { // '-'
        negative = true
        utf8.formIndex(after: &i)
    } else if utf8[i] == 0x2B { // '+'
        utf8.formIndex(after: &i)
    }
    if i < end, utf8[i] == 0x30 {
        let next = utf8.index(after: i)
        if next < end, utf8[next] == 0x78 || utf8[next] == 0x58 {
            i = utf8.index(after: next)
        }
    }
    var value: UInt64 = 0
    var overflow = false
    var digits = 0
    while i < end {
        let b = utf8[i]
        let digit: UInt64
        if b >= 0x30, b <= 0x39 {
            digit = UInt64(b - 0x30)
        } else if b >= 0x61, b <= 0x66 {
            digit = UInt64(b - 0x61 + 10)
        } else if b >= 0x41, b <= 0x46 {
            digit = UInt64(b - 0x41 + 10)
        } else {
            break
        }
        digits += 1
        let (shifted, ov1) = value.multipliedReportingOverflow(by: 16)
        let (added, ov2) = shifted.addingReportingOverflow(digit)
        if ov1 || ov2 {
            overflow = true
        } else {
            value = added
        }
        utf8.formIndex(after: &i)
    }
    guard digits > 0 else { return nil }
    if negative {
        if overflow || value >= UInt64(Int.max) + 1 { return Int.min }
        return -Int(value)
    } else {
        if overflow || value >= UInt64(Int.max) { return Int.max }
        return Int(value)
    }
}

@inline(__always)
private func hasASCIIPrefixCaseInsensitive<C: Collection>(_ utf8: C, _ lowerPrefix: StaticString) -> Bool where C.Element == UInt8 {
    lowerPrefix.withUTF8Buffer { prefix in
        var i = utf8.startIndex
        let end = utf8.endIndex
        for target in prefix {
            guard i < end else { return false }
            var b = utf8[i]
            if b >= 0x41, b <= 0x5A { b += 32 }
            guard b == target else { return false }
            utf8.formIndex(after: &i)
        }
        return true
    }
}

@inline(__always)
private func trimASCIIWhitespace(_ slice: Substring) -> Substring {
    var start = slice.startIndex
    var end = slice.endIndex
    while start < end, slice[start] == " " || slice[start] == "\t" {
        slice.formIndex(after: &start)
    }
    while end > start {
        let prev = slice.index(before: end)
        if slice[prev] == " " || slice[prev] == "\t" {
            end = prev
        } else {
            break
        }
    }
    return slice[start ..< end]
}

@inline(__always)
private func trimWhitespace(_ slice: Substring) -> Substring {
    var start = slice.startIndex
    var end = slice.endIndex
    while start < end, slice[start].isWhitespace {
        slice.formIndex(after: &start)
    }
    while end > start {
        let prev = slice.index(before: end)
        if slice[prev].isWhitespace {
            end = prev
        } else {
            break
        }
    }
    return slice[start ..< end]
}

@inline(__always)
private func upToNewline(_ slice: Substring) -> Substring {
    slice.prefix(while: { !$0.isNewline })
}

@inline(__always)
private func isASSNumberStart(_ ch: Character?) -> Bool {
    guard let ch else { return false }
    return ch == "+" || ch == "-" || ch.isNumber
}

private func scanLeadingDouble(_ slice: Substring) -> Double? {
    let utf8 = slice.utf8
    var i = utf8.startIndex
    let end = utf8.endIndex
    guard i < end else { return nil }
    if utf8[i] == 0x2B || utf8[i] == 0x2D {
        utf8.formIndex(after: &i)
    }
    var hasDigits = false
    while i < end, utf8[i] >= 0x30, utf8[i] <= 0x39 {
        hasDigits = true
        utf8.formIndex(after: &i)
    }
    if i < end, utf8[i] == 0x2E {
        utf8.formIndex(after: &i)
        while i < end, utf8[i] >= 0x30, utf8[i] <= 0x39 {
            hasDigits = true
            utf8.formIndex(after: &i)
        }
    }
    guard hasDigits else { return nil }
    if i < end, utf8[i] == 0x65 || utf8[i] == 0x45 {
        let expStart = i
        utf8.formIndex(after: &i)
        if i < end, utf8[i] == 0x2B || utf8[i] == 0x2D {
            utf8.formIndex(after: &i)
        }
        var expDigits = false
        while i < end, utf8[i] >= 0x30, utf8[i] <= 0x39 {
            expDigits = true
            utf8.formIndex(after: &i)
        }
        if !expDigits {
            i = expStart
        }
    }
    return Double(slice[slice.startIndex ..< i])
}

private func scanLeadingInt(_ slice: Substring) -> Int? {
    let utf8 = slice.utf8
    var i = utf8.startIndex
    let end = utf8.endIndex
    guard i < end else { return nil }
    var negative = false
    if utf8[i] == 0x2D {
        negative = true
        utf8.formIndex(after: &i)
    } else if utf8[i] == 0x2B {
        utf8.formIndex(after: &i)
    }
    var value: UInt64 = 0
    var overflow = false
    var digits = 0
    while i < end, utf8[i] >= 0x30, utf8[i] <= 0x39 {
        let digit = UInt64(utf8[i] - 0x30)
        digits += 1
        let (mul, ov1) = value.multipliedReportingOverflow(by: 10)
        let (add, ov2) = mul.addingReportingOverflow(digit)
        if ov1 || ov2 {
            overflow = true
        } else {
            value = add
        }
        utf8.formIndex(after: &i)
    }
    guard digits > 0 else { return nil }
    if negative {
        if overflow || value >= UInt64(Int.max) + 1 { return Int.min }
        return -Int(value)
    } else {
        if overflow || value >= UInt64(Int.max) { return Int.max }
        return Int(value)
    }
}
