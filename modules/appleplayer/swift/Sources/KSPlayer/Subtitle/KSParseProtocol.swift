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
        groups = groups.mergeSortBottomUp { $0 < $1 }
        return groups
    }
}

public class AssParse: KSParseProtocol {
    private var styleMap = [String: ASSStyle]()
    private static let defaultEventKeys = ["Layer", "Start", "End", "Style", "Name", "MarginL", "MarginR", "MarginV", "Effect", "Text"]
    private var eventKeys = defaultEventKeys

    public func canParse(scanner: Scanner) -> Bool {
        styleMap.removeAll()
        eventKeys = Self.defaultEventKeys
        guard scanner.scanString("[Script Info]") != nil else {
            return false
        }

        var styleKeys: [String] = []
        while !scanner.isAtEnd {
            let start = scanner.currentIndex
            let line = scanner.scanSubtitleLine().trimmingCharacters(in: .whitespaces)
            guard scanner.currentIndex > start else { return false }
            if line.lowercased() == "[events]" {
                break
            }
            if line.lowercased().hasPrefix("format:") {
                styleKeys = line.dropFirst("Format:".count).components(separatedBy: ",")
                    .map { $0.trimmingCharacters(in: .whitespaces) }
                break
            }
        }
        guard !styleKeys.isEmpty || !scanner.isAtEnd else { return false }

        while !scanner.isAtEnd {
            let start = scanner.currentIndex
            let line = scanner.scanSubtitleLine().trimmingCharacters(in: .whitespaces)
            guard scanner.currentIndex > start else { return false }
            let lowercasedLine = line.lowercased()
            if lowercasedLine.hasPrefix("style:") {
                let values = line.dropFirst("Style:".count).components(separatedBy: ",")
                guard let name = values.first?.trimmingCharacters(in: .whitespaces), !name.isEmpty else {
                    continue
                }
                var fields: [String: String] = [:]
                for (key, value) in zip(styleKeys.dropFirst(), values.dropFirst()) {
                    fields[key] = value.trimmingCharacters(in: .whitespaces)
                }
                styleMap[name] = fields.parseASSStyle()
            } else if lowercasedLine == "[events]" || line.isEmpty {
                continue
            } else if lowercasedLine.hasPrefix("format:") {
                let keys = line.dropFirst("Format:".count).components(separatedBy: ",")
                    .map { $0.trimmingCharacters(in: .whitespaces) }
                guard let firstKey = keys.first, !firstKey.isEmpty else { return false }
                eventKeys = keys
                break
            } else if lowercasedLine.hasPrefix("dialogue:") {
                scanner.currentIndex = start
                break
            }
        }
        return true
    }

    // FFmpeg ASS rectangles omit the Dialogue prefix and packet timestamps.
    public func parsePart(scanner: Scanner) -> SubtitlePart? {
        var line = scanner.scanSubtitleLine().drop(while: { $0.isWhitespace })
        let isDialogue = line.prefix("Dialogue:".count).lowercased() == "dialogue:"
        if isDialogue {
            line = line.dropFirst("Dialogue:".count)
        } else if let colon = line.firstIndex(of: ":"),
                  !line[..<colon].isEmpty,
                  line[..<colon].allSatisfy({ $0.isLetter })
        {
            // `[Events]` also carries Comment/Picture/Sound/Movie/Command
            // rows. Parsed as an FFmpeg rectangle they produced a visible cue
            // at t=0; only Dialogue (and prefix-free libass rectangles) render.
            return nil
        }
        let keys = isDialogue ? eventKeys : eventKeys.enumerated().compactMap { $0.offset == 1 ? nil : $0.element }
        guard !keys.isEmpty else { return nil }
        let values = line.split(separator: ",", maxSplits: keys.count - 1, omittingEmptySubsequences: false)
        var dic = [String: String]()
        for (key, value) in zip(keys, values) {
            dic[key] = String(value.drop(while: { $0.isWhitespace }))
        }
        let start: TimeInterval
        let end: TimeInterval
        if let startString = dic["Start"], let endString = dic["End"] {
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
        if let style = dic["Style"], let assStyle = styleMap[style] {
            attributes = assStyle.attrs
            textPosition = assStyle.textPosition
            if let marginL = assMargin(dic["MarginL"], inheritsOnZero: true) {
                textPosition.leftMargin = marginL
            }
            if let marginR = assMargin(dic["MarginR"], inheritsOnZero: true) {
                textPosition.rightMargin = marginR
            }
            if let marginV = assMargin(dic["MarginV"], inheritsOnZero: true) {
                textPosition.verticalMargin = marginV
            }
        } else {
            textPosition = TextPosition()
        }
        guard var text = dic["Text"] else {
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

private func assClamped(_ value: Double?, to range: ClosedRange<Double>) -> CGFloat? {
    guard let value, value.isFinite else { return nil }
    return CGFloat(min(range.upperBound, max(range.lowerBound, value)))
}

private func assMargin(_ value: String?, inheritsOnZero: Bool = false) -> CGFloat? {
    let margin = value.flatMap(Double.init)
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
        // Track active bold independently of the resolved font so `\fn` changes
        // preserve inherited bold from the base style or an earlier `\b1`.
        var activeBold: Bool? = ((attributed[.font] as? UIFont)?.fontDescriptor.symbolicTraits.contains(.traitBold) == true) ? true : nil
        for lineCode in lineCodes {
            attributedStr.append(
                lineCode.0.parseStyle(
                    attributes: &attributed,
                    style: lineCode.1,
                    textPosition: &textPosition,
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
        return result
    }

    func parseStyle(attributes: inout [NSAttributedString.Key: Any], style: String?, textPosition: inout TextPosition) -> NSAttributedString {
        var activeBold: Bool? = ((attributes[.font] as? UIFont)?.fontDescriptor.symbolicTraits.contains(.traitBold) == true) ? true : nil
        return parseStyle(attributes: &attributes, style: style, textPosition: &textPosition, activeBold: &activeBold)
    }

    private func parseStyle(
        attributes: inout [NSAttributedString.Key: Any],
        style: String?,
        textPosition: inout TextPosition,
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
        for item in subStyleArr {
            let scanner = Scanner(string: item)
            scanner.charactersToBeSkipped = nil
            guard let head = scanner.scanCharacter() else { continue }
            func rest() -> Substring {
                item[scanner.currentIndex...]
            }
            // Match the whole tag name, not just its first letter: `\bord`
            // and `\blur` are not `\b` (they used to clear the bold state),
            // `\clip` is not `\c` (it cleared the colour), and `\iclip` is
            // not `\i`.
            switch head {
            case "a":
                if scanner.scanString("n") != nil {
                    textPosition.ass(alignment: scanner.scanUpToCharacters(from: .newlines))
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
            case "s":
                if scanner.scanString("had") != nil {
                    if let size = assClamped(scanner.scanDouble(), to: 0 ... 100) {
                        shadow = shadow ?? NSShadow()
                        shadow?.shadowOffset = CGSize(width: size, height: size)
                        shadow?.shadowBlurRadius = size
                    }
                    attributes[.shadow] = shadow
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
                        shadow = shadow ?? NSShadow()
                        shadow?.shadowColor = color
                        attributes[.shadow] = shadow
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
        var attributes: [NSAttributedString.Key: Any] = [:]
        if let fontName = self["Fontname"], let fontSize = self["Fontsize"].flatMap(Double.init).flatMap(assFontSize) {
            var font = UIFont(name: fontName, size: fontSize) ?? UIFont.systemFont(ofSize: fontSize)
            if let degrees = self["Angle"].flatMap(Double.init), degrees.isFinite, degrees != 0 {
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
        if let assColor = self["PrimaryColour"] {
            attributes[.foregroundColor] = UIColor(assColor: assColor)
        }
        if assFlag(self["Bold"]) {
            // Bold is a font weight. Writing `.expansion` stretched the glyphs
            // horizontally and never made them heavier.
            if let font = attributes[.font] as? UIFont {
                attributes[.font] = assBoldFont(font, bold: true)
            } else if let fontSize = self["Fontsize"].flatMap(Double.init).flatMap(assFontSize) {
                attributes[.font] = UIFont.boldSystemFont(ofSize: fontSize)
            }
        }
        if self["Italic"] == "1" {
            attributes[.obliqueness] = 1
        }
        if self["Underline"] == "1" {
            attributes[.underlineStyle] = NSUnderlineStyle.single.rawValue
        }
        if self["StrikeOut"] == "1" {
            attributes[.strikethroughStyle] = NSUnderlineStyle.single.rawValue
        }

//        if let scaleX = self["ScaleX"].flatMap(Double.init), scaleX != 100 {
//            attributes[.expansion] = scaleX / 100.0
//        }
//        if let scaleY = self["ScaleY"].flatMap(Double.init), scaleY != 100 {
//            attributes[.baselineOffset] = scaleY - 100.0
//        }

//        if let spacing = self["Spacing"].flatMap(Double.init) {
//            attributes[.kern] = CGFloat(spacing)
//        }

        if self["BorderStyle"] == "1" {
            if let strokeWidth = assClamped(self["Outline"].flatMap(Double.init), to: 0 ... 100), strokeWidth > 0 {
                attributes[.strokeWidth] = -strokeWidth
                if let assColor = self["OutlineColour"] {
                    attributes[.strokeColor] = UIColor(assColor: assColor)
                }
            }
            if let assColor = self["BackColour"],
               let shadowOffset = assClamped(self["Shadow"].flatMap(Double.init), to: 0 ... 100),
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
        textPosition.ass(alignment: self["Alignment"])
        if let marginL = assMargin(self["MarginL"]) {
            textPosition.leftMargin = marginL
        }
        if let marginR = assMargin(self["MarginR"]) {
            textPosition.rightMargin = marginR
        }
        if let marginV = assMargin(self["MarginV"]) {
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
