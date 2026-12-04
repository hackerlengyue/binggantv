//
//  KSParseProtocol.swift
//  KSPlayer-7de52535
//
//  Created by kintan on 2018/8/7.
//
import Foundation
import SwiftUI
#if !canImport(UIKit)
import AppKit
#else
import UIKit
#endif
public protocol KSParseProtocol {
    func canParse(scanner: Scanner) -> Bool
    func parsePart(scanner: Scanner) -> SubtitlePart?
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
        groups = groups.enumerated().sorted { lhs, rhs in
            if lhs.element.start != rhs.element.start {
                return lhs.element.start < rhs.element.start
            }
            return lhs.offset < rhs.offset
        }.map(\.element)
        return groups
    }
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
    private var eventKeys = defaultEventKeys
    private var playResSize: CGSize?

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
                    return true
                }
            case .other:
                continue
            }
        }
        playResSize = TextPosition.resolvedASSPlayRes(CGSize(width: playResX, height: playResY))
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
    public func parsePart(scanner: Scanner) -> SubtitlePart? {
        var line = scanner.scanSubtitleLine().drop(while: { $0.isWhitespace })
        guard !line.isEmpty else { return nil }
        let isDialogue = line.prefix("Dialogue:".count).lowercased() == "dialogue:"
        if isDialogue {
            line = line.dropFirst("Dialogue:".count)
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
        let keys: [String]
        if isDialogue {
            keys = eventKeys
        } else {
            let filtered = eventKeys.filter { $0 != "start" && $0 != "end" }
            keys = ["readorder"] + filtered
        }
        guard !keys.isEmpty else { return nil }
        let values = line.split(separator: ",", maxSplits: keys.count - 1, omittingEmptySubsequences: false)
        var dic = [String: String]()
        for (key, value) in zip(keys, values) {
            dic[key] = String(value.drop(while: { $0.isWhitespace }))
        }
        let start: TimeInterval
        let end: TimeInterval
        if let startString = dic["start"], let endString = dic["end"] {
            start = startString.parseDuration()
            end = endString.parseDuration()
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
        if let assStyle = resolveStyle(named: dic["style"]) {
            attributes = assStyle.attrs
            textPosition = assStyle.textPosition
        } else {
            textPosition = TextPosition()
        }
        textPosition.playRes = TextPosition.resolvedASSPlayRes(playResSize)
        if let layerRaw = dic["layer"]?.trimmingCharacters(in: .whitespaces),
           let layer = Int(layerRaw)
        {
            textPosition.layer = layer
        }
        if let marginL = assMargin(dic["marginl"], inheritsOnZero: true) {
            textPosition.leftMargin = marginL
        }
        if let marginR = assMargin(dic["marginr"], inheritsOnZero: true) {
            textPosition.rightMargin = marginR
        }
        if let marginV = assMargin(dic["marginv"], inheritsOnZero: true) {
            textPosition.verticalMargin = marginV
        }
        guard var text = dic["text"] else {
            return nil
        }
        text = text.replacingOccurrences(of: "\\N", with: "\n")
        text = text.replacingOccurrences(of: "\\n", with: "\n")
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
    #if canImport(UIKit)
    guard let descriptor = font.fontDescriptor.withSymbolicTraits(traits) else {
        return bold ? UIFont.boldSystemFont(ofSize: font.pointSize) : UIFont.systemFont(ofSize: font.pointSize)
    }
    return UIFont(descriptor: descriptor, size: font.pointSize)
    #else
    let descriptor = font.fontDescriptor.withSymbolicTraits(traits)
    guard let resolved = UIFont(descriptor: descriptor, size: font.pointSize) else {
        return bold ? UIFont.boldSystemFont(ofSize: font.pointSize) : UIFont.systemFont(ofSize: font.pointSize)
    }
    return resolved
    #endif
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
        let scanner = Scanner(string: self)
        scanner.charactersToBeSkipped = nil
        var result = [(String, String?)]()
        var style: String?
        while !scanner.isAtEnd {
            let start = scanner.currentIndex
            if scanner.scanString("{") != nil {
                let block = scanner.scanUpToString("}") ?? ""
                _ = scanner.scanString("}")
                // Adjacent override blocks with no text between them apply
                // together: `{\b1}{\i1}x` used to keep only the last block, so
                // its bold was lost and later blocks could also clear earlier
                // tags by replacing the style string.
                if let existing = style {
                    style = block.isEmpty ? existing : existing + "\\" + block
                } else {
                    style = block
                }
            } else if let text = scanner.scanUpToString("{") {
                result.append((text, style))
                // Attribute state carries over through `attributes`, so the
                // next block only needs its own tags; keeping them all would
                // re-parse every earlier tag for each karaoke segment.
                style = nil
            }
            guard scanner.currentIndex > start else { break }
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
        let subStyleArr = style.components(separatedBy: "\\")
        var shadow = attributes[.shadow] as? NSShadow
        var shadowCopied = false
        func mutableShadow() -> NSShadow {
            if !shadowCopied {
                shadow = (shadow?.copy() as? NSShadow) ?? NSShadow()
                shadowCopied = true
            }
            return shadow!
        }
        for item in subStyleArr {
            let scanner = Scanner(string: item)
            scanner.charactersToBeSkipped = nil
            guard let head = scanner.scanCharacter() else { continue }
            func rest() -> Substring {
                item[scanner.currentIndex...]
            }
            // Match the whole tag name, not just its first letter: `\bord`
            // and `\blur` are not `\b` (they used to clear the bold state),
            // `\clip` is not `\c` (it cleared the colour), `\iclip` is
            // not `\i`, and `\alpha` is not `\a`.
            switch head {
            case "a":
                if scanner.scanString("n") != nil {
                    let token = scanner.scanUpToCharacters(from: .newlines)?
                        .trimmingCharacters(in: .whitespaces) ?? ""
                    if token == "0" {
                        textPosition.verticalAlign = baseAlignment.0
                        textPosition.horizontalAlign = baseAlignment.1
                    } else {
                        textPosition.ass(alignment: token)
                    }
                } else {
                    let trimmed = rest().trimmingCharacters(in: .whitespaces)
                    if !trimmed.isEmpty, trimmed.allSatisfy(\.isNumber) {
                        if trimmed == "0" {
                            textPosition.verticalAlign = baseAlignment.0
                            textPosition.horizontalAlign = baseAlignment.1
                        } else {
                            textPosition.ssa(alignment: trimmed)
                        }
                    }
                }
            case "b":
                let tail = rest()
                // `\b` (bold/weight). `\bord`, `\blur` and `\be` continue with
                // a letter and are handled (ignored) elsewhere.
                if tail.isEmpty {
                    bold = true
                } else if tail.first == "+" || tail.first == "-" || tail.first?.isNumber == true,
                          let weight = scanner.scanDouble()
                {
                    bold = weight > 0
                }
            case "c":
                let tail = rest()
                if tail.first == "&" || tail.first?.isHexDigit == true {
                    let color = scanner.scanUpToCharacters(from: .newlines)?
                        .trimmingCharacters(in: .whitespaces)
                    attributes[.foregroundColor] = color.flatMap(UIColor.init(assColor:))
                }
            case "f":
                switch scanner.scanCharacter() {
                case "n":
                    // Font names may contain spaces; trim only the edges.
                    let name = scanner.scanUpToCharacters(from: .newlines)?
                        .trimmingCharacters(in: .whitespaces) ?? ""
                    fontName = name.isEmpty ? nil : name
                case "s":
                    fontSize = scanner.scanDouble().flatMap(assFontSize)
                default:
                    break
                }
            case "i":
                let tail = rest()
                if tail.isEmpty || tail.first == "+" || tail.first == "-" || tail.first?.isNumber == true {
                    attributes[.obliqueness] = assClamped(scanner.scanDouble(), to: -4 ... 4)
                }
            case "p":
                if scanner.scanString("os(") != nil {
                    let coords = scanner.scanUpToString(")")?.components(separatedBy: ",")
                    if let coords, coords.count == 2,
                       let rawX = Double(coords[0].trimmingCharacters(in: .whitespaces)),
                       let rawY = Double(coords[1].trimmingCharacters(in: .whitespaces)),
                       let x = assClamped(rawX, to: -16384 ... 16384),
                       let y = assClamped(rawY, to: -16384 ... 16384)
                    {
                        textPosition.pos = CGPoint(x: x, y: y)
                    }
                }
            case "s":
                if scanner.scanString("had") != nil {
                    if let size = assClamped(scanner.scanDouble(), to: 0 ... 100) {
                        let copy = mutableShadow()
                        copy.shadowOffset = CGSize(width: size, height: size)
                        copy.shadowBlurRadius = size
                        attributes[.shadow] = copy
                    }
                } else {
                    let tail = rest()
                    if tail.isEmpty || tail.first == "+" || tail.first == "-" || tail.first?.isNumber == true {
                        attributes[.strikethroughStyle] = scanner.scanInt()
                    }
                }
            case "u":
                let tail = rest()
                if tail.isEmpty || tail.first == "+" || tail.first == "-" || tail.first?.isNumber == true {
                    attributes[.underlineStyle] = scanner.scanInt()
                }
            case "1", "2", "3", "4":
                if scanner.scanString("c") != nil {
                    let colorString = scanner.scanUpToCharacters(from: .newlines)?
                        .trimmingCharacters(in: .whitespaces)
                    let color = colorString.flatMap(UIColor.init(assColor:))
                    if head == "1" {
                        attributes[.foregroundColor] = color
                    } else if head == "2" {
                        // 还不知道这个要设置到什么颜色上
//                        attributes[.backgroundColor] = color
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
            var resolved = UIFont(name: fontName, size: size) ?? UIFont.systemFont(ofSize: size)
            if let effectiveBold = bold ?? activeBold {
                resolved = assBoldFont(resolved, bold: effectiveBold)
            }
            attributes[.font] = resolved
        } else if let fontSize {
            var resolved: UIFont
            if let current = font {
                #if canImport(UIKit)
                resolved = UIFont(descriptor: current.fontDescriptor, size: fontSize)
                #else
                resolved = UIFont(descriptor: current.fontDescriptor, size: fontSize) ?? UIFont.systemFont(ofSize: fontSize)
                #endif
            } else {
                resolved = UIFont.systemFont(ofSize: fontSize)
            }
            if let effectiveBold = bold ?? activeBold {
                resolved = assBoldFont(resolved, bold: effectiveBold)
            }
            attributes[.font] = resolved
        } else if let bold {
            if let font {
                attributes[.font] = assBoldFont(font, bold: bold)
            } else if bold {
                attributes[.font] = UIFont.boldSystemFont(ofSize: UIFont.systemFontSize)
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
                #if !canImport(UIKit)
                let matrix = AffineTransform(rotationByRadians: radians)
                #else
                let matrix = CGAffineTransform(rotationAngle: radians)
                #endif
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

    public func parsePart(scanner: Scanner) -> SubtitlePart? {
        scanner.scanTimedSubtitle(skipCommentBlocks: false)
    }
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
            let times = headerLine.components(separatedBy: "-->")
            guard times.count == 2 else { continue }
            let startToken = times[0].trimmingCharacters(in: .whitespaces)
            guard startToken.contains(":"), startToken.first?.isNumber == true,
                  let end = times[1].split(whereSeparator: { $0.isWhitespace }).first,
                  end.contains(":"), end.first?.isNumber == true else { continue }

            var lines = [String]()
            while !isAtEnd {
                let line = scanSubtitleLine()
                guard !line.isEmpty else { break }
                lines.append(line)
            }
            let text = lines.joined(separator: "\n")
            let markup = skipCommentBlocks ? Self.webVTTMarkup : Self.subRipMarkup
            let range = NSRange(text.startIndex..., in: text)
            let plainText = markup.stringByReplacingMatches(in: text, range: range, withTemplate: "")
            return SubtitlePart(startToken.parseDuration(), String(end).parseDuration(), attributedString: NSAttributedString(string: plainText))
        }
        return nil
    }
}
