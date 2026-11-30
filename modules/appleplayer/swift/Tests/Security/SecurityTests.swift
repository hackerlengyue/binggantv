import AVFoundation
import Foundation
import Testing
@testable import KSPlayer

struct SecurityTests {
    @Test func testHeaderControlsAreRejectedBeforeSerialization() {
        let controls = Array(0 ... 31) + Array(127 ... 159) + [0x2028, 0x2029]
        for codePoint in controls {
            let scalar = String(UnicodeScalar(codePoint)!)
            #expect(KSHTTPHeaderSanitizer.sanitizedValue(scalar + "value") == nil, "Leading U+\(codePoint)")
            #expect(KSHTTPHeaderSanitizer.sanitizedValue("val" + scalar + "ue") == nil, "Interior U+\(codePoint)")
            #expect(KSHTTPHeaderSanitizer.sanitizedValue("value" + scalar) == nil, "Trailing U+\(codePoint)")
        }

        let options = KSOptions()
        options.userAgent = "valid agent"
        options.referer = "https://example.test/"
        #expect(options.formatContextOptions["user_agent"] as? String == "valid agent")
        #expect(options.formatContextOptions["referer"] as? String == "https://example.test/")
        options.userAgent = "invalid\u{007f}agent"
        options.referer = "https://example.test/\u{0085}"
        #expect(options.formatContextOptions["user_agent"] == nil)
        #expect(options.formatContextOptions["referer"] == nil)

        let blocked = ["Host", "Content-Length", "Transfer-Encoding", "Connection", "Keep-Alive", "Proxy-Connection",
                       "Proxy-Authorization", "Proxy-Authenticate", "TE", "Trailer", "Upgrade", "Expect",
                       "Bad Name", "Bad:Name", "Bad\u{0000}Name", "Non-ASCII-é", ""]
        var headers = Dictionary(uniqueKeysWithValues: blocked.map { ($0, "refused") })
        headers["X-Control"] = "invalid\u{2028}value"
        headers["X-Allowed"] = "  café  "
        options.appendHeader(headers)
        #expect(options.avOptions["AVURLAssetHTTPHeaderFieldsKey"] as? [String: String] == ["X-Allowed": "café"])
        #expect(options.formatContextOptions["headers"] as? String == "X-Allowed: café\r\n")
    }

    @Test func testProtocolAllowlistAppliedToFFmpegInputOptions() throws {
        let options = KSOptions()
        options.formatContextOptions["protocol_whitelist"] = "file"
        let forbidden = Set(["file", "subfile", "concat", "concatf", "pipe", "fd", "lavfi", "cache", "async"])
        let httpsHLS = Set(["tcp", "tls", "crypto", "http", "https"])
        for scheme in ["http", "https", "rtsp", "rtmp", "srt"] {
            let url = try #require(URL(string: "\(scheme)://example.test/stream"))
            let list = try #require(options.inputFormatOptions(for: url)["protocol_whitelist"] as? String)
            let protocols = Set(list.split(separator: ",").map(String.init))
            #expect(forbidden.isDisjoint(with: protocols), "\(scheme)")
            #expect(protocols.contains(scheme), "\(scheme)")
            if scheme == "https" {
                #expect(httpsHLS.isSubset(of: protocols))
            }
        }
        let local = URL(fileURLWithPath: "/tmp/clip.mp4")
        #expect(options.inputFormatOptions(for: local)["protocol_whitelist"] as? String == "file,crypto,data")
    }

    @Test func testCookieHeaderRejectsControlBytesAndSeparators() throws {
        // A cookie value is joined into one `Cookie: a=1; b=2` header, so a
        // CR/LF/NUL/VT/DEL/line-separator byte or a `;` in either half would
        // add fields of its own to the request head.
        let controls = Array(0 ... 31) + Array(127 ... 159) + [0x2028, 0x2029]
        for codePoint in controls {
            let scalar = String(UnicodeScalar(codePoint)!)
            #expect(KSOptions.cookieHeaderValue([(name: "sid", value: "safe" + scalar + "value")]) == nil,
                    "value with U+\(codePoint)")
            #expect(KSOptions.cookieHeaderValue([(name: "safe" + scalar + "name", value: "v")]) == nil,
                    "name with U+\(codePoint)")
        }
        // `;` is legal in an HTTPCookie name (Foundation accepts it) but would
        // split one pair into two fields; `=` or a space would forge a token.
        for name in ["sid;Domain=evil.test", "sid=1; Path=/x", "sid;Path=/", ";", "", "sp ace"] {
            #expect(KSOptions.cookieHeaderValue([(name: name, value: "v")]) == nil, "name \(name)")
        }
        #expect(KSOptions.cookieHeaderValue([(name: "sid", value: "one;two")]) == nil)
        #expect(KSOptions.cookieHeaderValue([(name: "sid", value: "")]) == "sid=")
        // Values outside Latin-1 are refused: the header is written as bytes.
        #expect(KSOptions.cookieHeaderValue([(name: "sid", value: "日本語")]) == nil)
        // Well-formed pairs survive, spaces inside a value included, and ends
        // trimmed the same way `appendHeader` trims every other value.
        #expect(KSOptions.cookieHeaderValue([(name: "sid", value: "abc123"), (name: "theme", value: "dark mode")])
            == "sid=abc123; theme=dark mode")
        #expect(KSOptions.cookieHeaderValue([(name: "sid", value: " abc123 ")]) == "sid=abc123")
        // One bad pair must not discard the rest.
        #expect(KSOptions.cookieHeaderValue([(name: "sid", value: "a\u{0}b"), (name: "ok", value: "1")]) == "ok=1")
        #expect(KSOptions.cookieHeaderValue([(name: "sid", value: "x"), (name: "bad;name", value: "y")]) == "sid=x")

        // End to end through `setCookie`: the dictionary path `appendHeader`
        // actually joins into FFmpeg's `headers` with CRLF.
        let options = KSOptions()
        let good = try #require(HTTPCookie(properties: [.name: "sid", .value: "abc123", .domain: "example.test", .path: "/"]))
        var cookies = [good]
        if let badName = HTTPCookie(properties: [.name: "evil;Domain=attacker.test", .value: "a=b",
                                                 .domain: "example.test", .path: "/"]) {
            cookies.append(badName)
        }
        if let badValue = HTTPCookie(properties: [.name: "vt", .value: "a\u{0B}b", .domain: "example.test", .path: "/"]) {
            cookies.append(badValue)
        }
        options.setCookie(cookies)
        #expect((options.avOptions[AVURLAssetHTTPCookiesKey] as? [HTTPCookie])?.map(\.name) == ["sid"])
        let headers = try #require(options.formatContextOptions["headers"] as? String)
        #expect(headers == "Cookie: sid=abc123\r\n", "only the well-formed cookie is written, once")

        // Every pair refused: no Cookie line at all rather than an empty one.
        let empty = KSOptions()
        empty.setCookie([])
        #expect(empty.formatContextOptions["headers"] == nil)
    }

    @Test func testUserAgentAndRefererDedupedCaseInsensitively() throws {
        let headers = KSHTTPHeaderSanitizer.playbackHeaders(
            ["user-agent": "caller-agent", "USER-AGENT": "bad\u{0}agent",
             "REFERER": "https://caller.test/", "Referer": "bad\nvalue", "X-Allowed": "ok"],
            userAgent: "default-agent", referer: "https://default.test/"
        )
        let expected = ["User-Agent": "caller-agent", "Referer": "https://caller.test/", "X-Allowed": "ok"]
        #expect(headers == expected)

        let options = KSOptions()
        options.appendHeader(headers)
        #expect(options.avOptions["AVURLAssetHTTPHeaderFieldsKey"] as? [String: String] == expected)
        let serialized = try #require(options.formatContextOptions["headers"] as? String)
        #expect(Set(serialized.components(separatedBy: "\r\n").filter { !$0.isEmpty }) ==
            Set(expected.map { "\($0.key): \($0.value)" }))

        let preferred = KSHTTPHeaderSanitizer.playbackHeaders(
            ["User-Agent": "canonical", "User-AGENT": "alias", "REFERER": "bad\nvalue"],
            userAgent: "default-agent", referer: "https://default.test/"
        )
        #expect(preferred == ["User-Agent": "canonical", "Referer": "https://default.test/"])
    }

    @Test func testSubtitleHeaderReadsOnlyDeclaredBytes() {
        let bytes = Array("headerextra".utf8)
        bytes.withUnsafeBufferPointer { buffer in
            #expect(SubtitleDecode.decodeHeader(buffer.baseAddress, size: 6) == "header")
            #expect(SubtitleDecode.decodeHeader(buffer.baseAddress, size: 0) == nil)
            #expect(SubtitleDecode.decodeHeader(buffer.baseAddress, size: -1) == nil)
            #expect(SubtitleDecode.decodeHeader(buffer.baseAddress, size: SubtitleDecode.maxSubtitleHeaderSize + 1) == nil)
        }
        #expect(SubtitleDecode.decodeHeader(nil, size: 1) == nil)
    }

    @Test func testAudioFrameAllocationAndMergeStayBounded() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2))
        let maxPerPlane = AudioFrame.maxDataSize / 2
        for size in [-1, Int.min, Int.max, maxPerPlane + 1] {
            let frame = AudioFrame(dataSize: size, audioFormat: format)
            #expect(frame.dataSize == 0)
            #expect(frame.data.isEmpty)
        }

        let large = AudioFrame(dataSize: maxPerPlane, audioFormat: format)
        large.numberOfSamples = UInt32(maxPerPlane / MemoryLayout<Float>.size)
        #expect(large.dataSize == maxPerPlane)
        #expect(AudioFrame(array: [large, large]) == nil)
        #expect(AudioFrame(array: []) == nil)

        let first = AudioFrame(dataSize: 8, audioFormat: format)
        let second = AudioFrame(dataSize: 8, audioFormat: format)
        for frame in [first, second] {
            frame.numberOfSamples = 1
            for plane in frame.data {
                plane?.initialize(repeating: frame === first ? 1 : 2, count: 8)
            }
        }
        let merged = try #require(AudioFrame(array: [first, second]))
        #expect(merged.numberOfSamples == 2)
        #expect(merged.dataSize == 8)
        for plane in merged.data {
            let plane = try #require(plane)
            #expect(Array(UnsafeBufferPointer(start: plane, count: 8)) == [1, 1, 1, 1, 2, 2, 2, 2])
        }

        first.duration = Int64.max
        second.duration = 1
        #expect(AudioFrame(array: [first, second]) == nil)
        first.duration = 0
        first.size = Int32.max
        second.size = 1
        #expect(AudioFrame(array: [first, second]) == nil)
        first.numberOfSamples = UInt32.max
        #expect(first.toPCMBuffer() == nil)
        #expect(first.toCMSampleBuffer() == nil)
    }
}
