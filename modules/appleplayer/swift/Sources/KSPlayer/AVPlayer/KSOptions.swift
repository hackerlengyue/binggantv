//
//  KSOptions.swift
//  KSPlayer-tvOS
//
//  Created by kintan on 2018/3/9.
//

import AVFoundation
#if os(tvOS) || os(xrOS)
import DisplayCriteria
#endif
import OSLog

#if canImport(UIKit)
import UIKit
#endif
open class KSOptions {
    /// 最低缓存视频时间
    @Published
    public var preferredForwardBufferDuration = KSOptions.preferredForwardBufferDuration
    /// Forward buffer cap passed to AVPlayerItem.preferredForwardBufferDuration.
    /// Zero lets AVFoundation manage ABR read-ahead automatically.
    @Published
    public var avPlayerForwardBufferDuration: TimeInterval = 0
    /// 最大缓存视频时间
    public var maxBufferDuration = KSOptions.maxBufferDuration
    /// 是否开启秒开
    public var isSecondOpen = KSOptions.isSecondOpen
    /// 开启精确seek
    public var isAccurateSeek = KSOptions.isAccurateSeek
    /// Applies to short videos only
    public var isLoopPlay = KSOptions.isLoopPlay
    /// seek完是否自动播放
    public var isSeekedAutoPlay = KSOptions.isSeekedAutoPlay
    /*
     AVSEEK_FLAG_BACKWARD: 1
     AVSEEK_FLAG_BYTE: 2
     AVSEEK_FLAG_ANY: 4
     AVSEEK_FLAG_FRAME: 8
     */
    public var seekFlags = Int32(1)
    // ffmpeg only cache http
    // 这个开关不能用，因为ff_tempfile: Cannot open temporary file
    public var cache = false
    //  record stream
    public var outputURL: URL?
    public var avOptions = [String: Any]()
    // FFmpeg's GnuTLS backend defaults to skipping peer verification.
    private static let tlsDefaults: [String: Any] = ["tls_verify": 1]
    public var formatContextOptions = KSOptions.tlsDefaults
    public var decoderOptions = [String: Any]()
    public var probesize: Int64?
    public var maxAnalyzeDuration: Int64?
    public var lowres = UInt8(0)
    public var nobuffer = false
    public var codecLowDelay = false
    public var startPlayTime: TimeInterval = 0
    public var startPlayRate: Float = 1.0
    public var registerRemoteControll: Bool = true // 默认支持来自系统控制中心的控制
    public var firstPlayerTypeOverride: MediaPlayerProtocol.Type?
    public var secondPlayerTypeOverride: MediaPlayerProtocol.Type?
    public var disableFallbackPlayer: Bool = false
    public var referer: String? {
        didSet {
            // `referer` reaches FFmpeg's `http` context as a raw request header,
            // so an interior CRLF would let the caller append headers of their
            // choosing to every request. Sanitize the whole value, not just its
            // ends. Assigning here does not re-enter didSet, so this converges.
            let sanitized = referer.flatMap { KSHTTPHeaderSanitizer.sanitizedValue($0) }
            if referer != sanitized {
                referer = sanitized
            }
            formatContextOptions["referer"] = sanitized
        }
    }

    public var userAgent: String? = "KSPlayer" {
        didSet {
            let sanitized = userAgent.flatMap { KSHTTPHeaderSanitizer.sanitizedValue($0) }
            if userAgent != sanitized {
                userAgent = sanitized
            }
            formatContextOptions["user_agent"] = sanitized
        }
    }

    // audio
    private let audioFilterLock = NSLock()
    private var storedAudioFilters = [String]()
    /// Mirrors `videoFilters`: the audio decode thread joins this array while
    /// the control thread rewrites the `atempo` entry on a rate change.
    public var audioFilters: [String] {
        get { audioFilterLock.withLock { storedAudioFilters } }
        set { audioFilterLock.withLock { storedAudioFilters = newValue } }
        _modify {
            audioFilterLock.lock()
            defer { audioFilterLock.unlock() }
            yield &storedAudioFilters
        }
    }

    /// Replaces the audio filter chain under one lock, so a control-thread
    /// rewrite cannot interleave with a decode-thread read.
    func updateAudioFilters(_ transform: ([String]) -> [String]) {
        audioFilterLock.withLock { storedAudioFilters = transform(storedAudioFilters) }
    }
    public var syncDecodeAudio = false
    // sutile
    public var autoSelectEmbedSubtitle = true
    public var isSeekImageSubtitle = false
    // video
    public var display = DisplayEnum.plane
    public var videoDelay = 0.0 // s
    private let videoFilterLock = NSLock()
    private var detectsInterlacing = false
    public var autoDeInterlace: Bool {
        get { videoFilterLock.withLock { detectsInterlacing } }
        set { videoFilterLock.withLock { detectsInterlacing = newValue } }
    }
    public var deinterlaceMode: Int?
    public var forceAVSync = false
    public var preferredPeakBitRate: Double?
    public var autoRotate = true
    public var destinationDynamicRange: DynamicRange?
    public var videoAdaptable = true
    private var storedVideoFilters = [String]()
    public var videoFilters: [String] {
        get { videoFilterLock.withLock { storedVideoFilters } }
        set { videoFilterLock.withLock { storedVideoFilters = newValue } }
        _modify {
            videoFilterLock.lock()
            defer { videoFilterLock.unlock() }
            yield &storedVideoFilters
        }
    }
    public var syncDecodeVideo = false
    public var hardwareDecode = KSOptions.hardwareDecode
    public var asynchronousDecompression = KSOptions.asynchronousDecompression
    public var videoDisable = false
    public var canStartPictureInPictureAutomaticallyFromInline = KSOptions.canStartPictureInPictureAutomaticallyFromInline
    public var automaticWindowResize = true
    @Published
    public var videoInterlacingType: VideoInterlacingType?
    private var videoClockDelayCount = 0

    public internal(set) var formatName = ""
    public var explicitLiveStream = false
    public var isLiveStream = false
    public internal(set) var prepareTime = 0.0
    public internal(set) var dnsStartTime = 0.0
    public internal(set) var tcpStartTime = 0.0
    public internal(set) var tcpConnectedTime = 0.0
    public internal(set) var openTime = 0.0
    public internal(set) var findTime = 0.0
    public internal(set) var readyTime = 0.0
    public internal(set) var readAudioTime = 0.0
    public internal(set) var readVideoTime = 0.0
    public internal(set) var decodeAudioTime = 0.0
    public internal(set) var decodeVideoTime = 0.0
    public init() {
        formatContextOptions["user_agent"] = userAgent
        // 参数的配置可以参考protocols.texi 和 http.c
        // 这个一定要，不然有的流就会判断不准FieldOrder
        formatContextOptions["scan_all_pmts"] = 1
        // ts直播流需要加这个才能一直直播下去，不然播放一小段就会结束了。
        formatContextOptions["reconnect"] = 1
        formatContextOptions["reconnect_streamed"] = 1
        // 这个是用来开启http的链接复用（keep-alive）。vlc默认是打开的，所以这边也默认打开。
        // 开启这个，百度网盘的视频链接无法播放
        // formatContextOptions["multiple_requests"] = 1
        // 下面是用来处理秒开的参数，有需要的自己打开。默认不开，不然在播放某些特殊的ts直播流会频繁卡顿。
//        formatContextOptions["auto_convert"] = 0
//        formatContextOptions["fps_probe_size"] = 3
//        formatContextOptions["rw_timeout"] = 10_000_000
//        formatContextOptions["max_analyze_duration"] = 300 * 1000
        // 开启这个，纯ipv6地址会无法播放。并且有些视频结束了，但还会一直尝试重连。所以这个值默认不设置
//        formatContextOptions["reconnect_at_eof"] = 1
        // 开启这个，会导致tcp Failed to resolve hostname 还会一直重试
//        formatContextOptions["reconnect_on_network_error"] = 1
        // There is total different meaning for 'listen_timeout' option in rtmp
        // set 'listen_timeout' = -1 for rtmp、rtsp
//        formatContextOptions["listen_timeout"] = 3
        decoderOptions["threads"] = "auto"
        decoderOptions["refcounted_frames"] = "1"
    }

    /**
     you can add http-header or other options which mentions in https://developer.apple.com/reference/avfoundation/avurlasset/initialization_options

     to add http-header init options like this
     ```
     options.appendHeader(["Referer":"https:www.xxx.com"])
     ```
     */
    public func appendHeader(_ header: [String: String]) {
        // Every header reaches two sinks that both treat it as raw HTTP text:
        // FFmpeg's `headers` option (joined with CRLF into the request head) and
        // AVFoundation's AVURLAssetHTTPHeaderFieldsKey. A header name carrying a
        // space, colon or control byte, a value carrying CR/LF/NUL, or a framing
        // /hop-by-hop field name each lets the caller smuggle a request. Drop
        // those entries instead of passing them on.
        var accepted = [String: String]()
        for (name, value) in header {
            if let value = KSHTTPHeaderSanitizer.sanitizedValue(value, for: name) {
                accepted[name] = value
            }
        }
        guard !accepted.isEmpty else { return }
        var oldValue = avOptions["AVURLAssetHTTPHeaderFieldsKey"] as? [String: String] ?? [
            String: String
        ]()
        oldValue.merge(accepted) { _, new in new }
        avOptions["AVURLAssetHTTPHeaderFieldsKey"] = oldValue
        var str = formatContextOptions["headers"] as? String ?? ""
        for (key, value) in accepted {
            str.append("\(key): \(value)\r\n")
        }
        formatContextOptions["headers"] = str
    }

    public func setCookie(_ cookies: [HTTPCookie]) {
        let accepted = cookies.filter { Self.sanitizedCookieValue(name: $0.name, value: $0.value) != nil }
        avOptions[AVURLAssetHTTPCookiesKey] = accepted
        guard let cookieStr = Self.cookieHeaderValue(accepted.map { (name: $0.name, value: $0.value) }) else { return }
        appendHeader(["Cookie": cookieStr])
    }

    private static func sanitizedCookieValue(name: String, value: String) -> String? {
        // The HTTP token check excludes separators and controls from names.
        guard KSHTTPHeaderSanitizer.isValidName(name), !value.contains(";") else { return nil }
        return value.isEmpty ? "" : KSHTTPHeaderSanitizer.sanitizedValue(value)
    }

    static func cookieHeaderValue(_ pairs: [(name: String, value: String)]) -> String? {
        let sanitized = pairs.compactMap { pair -> String? in
            guard let value = sanitizedCookieValue(name: pair.name, value: pair.value) else { return nil }
            return "\(pair.name)=\(value)"
        }
        guard !sanitized.isEmpty else { return nil }
        return sanitized.joined(separator: "; ")
    }

    func inputFormatOptions(for url: URL) -> [String: Any] {
        // Callers may replace the entire dictionary when supplying a custom CA.
        var options = Self.tlsDefaults.merging(formatContextOptions) { _, caller in caller }
        options["protocol_whitelist"] = KSHTTPHeaderSanitizer.protocolWhitelist(for: url)
        return options
    }

    /// Builds FFmpeg input/AVIO options for fetching a nested resource (such as
    /// an HLS media playlist) belonging to `rootURL`.
    /// - `protocol_whitelist` stays pinned to `rootURL`'s local/remote class.
    /// - Origin-scoped headers (`headers` entries such as `Authorization`,
    ///   `Cookie`, `Referer`, custom API keys, plus `referer` and `cookies`)
    ///   are forwarded only when `requestURL` shares `rootURL`'s canonical
    ///   HTTP(S) origin; cross-origin hops strip them.
    func inputFormatOptions(for requestURL: URL, rootURL: URL) -> [String: Any] {
        var options = inputFormatOptions(for: rootURL)
        if !KSHTTPHeaderSanitizer.isSameOrigin(requestURL, rootURL) {
            let headerFilter = (options["headers"] as? String).map(KSHTTPHeaderSanitizer.filterCrossOriginHeaders)
            options.removeValue(forKey: "referer")
            options.removeValue(forKey: "cookies")
            options["headers"] = headerFilter?.filtered
        }
        return options
    }

    /// Custom TLS or proxy settings keep playlist redirects on the same origin.
    var hasCustomFFmpegTransportOptions: Bool {
        if skipsPlaylistTLSVerification {
            return true
        }
        for key in ["ca_file", "cert_file", "key_file", "http_proxy"] {
            if let value = formatContextOptions[key] as? String, !value.isEmpty {
                return true
            }
        }
        return false
    }

    var skipsPlaylistTLSVerification: Bool {
        (formatContextOptions["tls_verify"] as? Int) == 0 || (formatContextOptions["tls_verify"] as? String) == "0"
    }

    /// Builds the origin-scoped HTTP header dictionary for a single playlist
    /// request hop belonging to `rootURL`.
    func httpPlaylistHeaders(for requestURL: URL, rootURL: URL) -> [String: String] {
        let scoped = inputFormatOptions(for: requestURL, rootURL: rootURL)
        var result = [String: String]()
        var seenLowercased = Set<String>()
        if let rawHeaders = scoped["headers"] as? String {
            for rawLine in rawHeaders.split(whereSeparator: \.isNewline) {
                let line = String(rawLine)
                guard let colon = line.firstIndex(of: ":") else { continue }
                let name = line[..<colon].trimmingCharacters(in: .whitespaces)
                let value = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
                guard !name.isEmpty, !value.isEmpty else { continue }
                result[name] = value
                seenLowercased.insert(name.lowercased())
            }
        }
        if let referer = scoped["referer"] as? String, !referer.isEmpty, !seenLowercased.contains("referer") {
            result["Referer"] = referer
            seenLowercased.insert("referer")
        }
        if let records = scoped["cookies"] as? String, !seenLowercased.contains("cookie") {
            result["Cookie"] = Self.playlistCookieHeader(records, for: requestURL, rootURL: rootURL)
        }
        if let userAgent = scoped["user_agent"] as? String, !userAgent.isEmpty, !seenLowercased.contains("user-agent") {
            result["User-Agent"] = userAgent
        }
        return result
    }

    private static func playlistCookieHeader(_ records: String, for url: URL, rootURL: URL) -> String? {
        guard let origin = KSHTTPHeaderSanitizer.canonicalOrigin(for: url),
              let rootPath = URLComponents(url: rootURL, resolvingAgainstBaseURL: true)?.percentEncodedPath,
              let urlPath = URLComponents(url: url, resolvingAgainstBaseURL: true)?.percentEncodedPath
        else { return nil }
        let path = urlPath.isEmpty ? "/" : urlPath
        let defaultPath = rootPath.lastIndex(of: "/").map { String(rootPath[..<$0]) } ?? ""
        let now = Date()
        let pairs: [(name: String, value: String)] = records.split(whereSeparator: \.isNewline).compactMap { record in
            let attributes = record.split(separator: ";").dropFirst().reduce(into: [String: String]()) { attributes, field in
                let parts = field.split(separator: "=", maxSplits: 1, omittingEmptySubsequences: false)
                let name = parts[0].trimmingCharacters(in: .whitespaces).lowercased()
                attributes[name] = parts.count == 2 ? parts[1].trimmingCharacters(in: .whitespaces) : ""
            }
            if let domain = attributes["domain"]?.lowercased() {
                let suffix = domain.hasPrefix(".") ? String(domain.dropFirst()) : domain
                guard !suffix.isEmpty, origin.host == suffix || origin.host.hasSuffix("." + suffix) else { return nil }
            }
            let cookiePath = attributes["path"].flatMap { $0.hasPrefix("/") ? $0 : nil }
                ?? (defaultPath.isEmpty ? "/" : defaultPath)
            guard path == cookiePath || path.hasPrefix(cookiePath.hasSuffix("/") ? cookiePath : cookiePath + "/"),
                  attributes["secure"] == nil || origin.scheme == "https",
                  let cookie = HTTPCookie.cookies(withResponseHeaderFields: ["Set-Cookie": String(record)], for: rootURL).first
            else { return nil }
            if let maxAge = attributes["max-age"].flatMap(Int64.init) {
                guard maxAge > 0 else { return nil }
            } else if let expires = cookie.expiresDate, expires <= now {
                return nil
            }
            return (cookie.name, cookie.value)
        }
        return cookieHeaderValue(pairs)
    }

    // 缓冲算法函数
    open func playable(capacitys: [CapacityProtocol], isFirst: Bool, isSeek: Bool) -> LoadingState {
        let packetCount = capacitys.map(\.packetCount).min() ?? 0
        let frameCount = capacitys.map(\.frameCount).min() ?? 0
        let isEndOfFile = capacitys.allSatisfy(\.isEndOfFile)
        let loadedTime = capacitys.map(\.loadedTime).min() ?? 0
        let hasVideoTrack = capacitys.contains { $0.mediaType == .video }
        // On live multicast/IPTV streams with video, minor audio packet drops can
        // briefly drain the audio queue by 10-20 ms while video still has frames.
        // AudioEnginePlayer pads those few milliseconds with silence while
        // KSClock extrapolates smoothly, so only treat a live stream as starved
        // when the video track itself (or every track on audio-only streams) runs dry.
        let isStarved: Bool
        if isLiveStream && hasVideoTrack {
            isStarved = capacitys.contains { $0.mediaType == .video && !$0.isEndOfFile && $0.packetCount == 0 && $0.frameCount == 0 }
        } else {
            isStarved = capacitys.contains { !$0.isEndOfFile && $0.packetCount == 0 && $0.frameCount == 0 }
        }
        let targetDuration: TimeInterval
        if isLiveStream {
            if isFirst {
                // Fast initial live start under secondOpen (~150 ms / 3-4 frames);
                // steady-state rebuffers (!isFirst) retain the 1.0-1.5 s cushion.
                targetDuration = isSecondOpen
                    ? min(preferredForwardBufferDuration, 0.15)
                    : preferredForwardBufferDuration
            } else if isSeek {
                targetDuration = preferredForwardBufferDuration / 2
            } else {
                // Mid-playback live rebuffer: cap wait time so a 1.0x broadcast does
                // not freeze for 3-5 seconds waiting for a VOD-sized buffer.
                targetDuration = min(preferredForwardBufferDuration, isSecondOpen ? 1.0 : 1.5)
            }
        } else {
            if isFirst, isSecondOpen {
                targetDuration = 0
            } else if isSeek {
                targetDuration = preferredForwardBufferDuration / 2
            } else {
                targetDuration = preferredForwardBufferDuration
            }
        }
        let progress = targetDuration == 0 ? 100 : loadedTime * 100.0 / targetDuration
        let isPlayable = capacitys.allSatisfy { capacity in
            if capacity.isEndOfFile && capacity.packetCount == 0 {
                return true
            }
            // Do not let lagging IPTV audio packets hold back initial video
            // playback; audio joins smoothly via clock sync once its first
            // frame decodes. Audio-only streams (!hasVideoTrack) and mid-stream
            // rebuffers (!isFirst) still gate on decoded audio frames.
            if capacity.mediaType == .audio, isFirst, hasVideoTrack {
                return true
            }
            guard capacity.frameCount >= 2 else {
                return false
            }
            if capacity.isEndOfFile {
                return true
            }
            if (syncDecodeVideo && capacity.mediaType == .video) || (syncDecodeAudio && capacity.mediaType == .audio) {
                return true
            }
            if isFirst || isSeek {
                // 让纯音频能更快的打开
                if capacity.mediaType == .audio {
                    return capacity.loadedTime >= self.preferredForwardBufferDuration / 2
                }
                if isSecondOpen {
                    if isFirst {
                        return isLiveStream ? capacity.loadedTime >= targetDuration : true
                    } else {
                        return capacity.loadedTime >= self.preferredForwardBufferDuration / 2
                    }
                }
            }
            return capacity.loadedTime >= targetDuration
        }
        return LoadingState(loadedTime: loadedTime, progress: progress, packetCount: packetCount,
                            frameCount: frameCount, isEndOfFile: isEndOfFile, isPlayable: isPlayable,
                            isFirst: isFirst, isSeek: isSeek, isStarved: isStarved)
    }

    open func adaptable(state: VideoAdaptationState?) -> (Int64, Int64)? {
        guard let state, state.fps.isFinite, state.fps > 0,
              maxBufferDuration.isFinite, maxBufferDuration >= 0,
              let last = state.bitRateStates.last, CACurrentMediaTime() - last.time > maxBufferDuration / 2,
              let index = state.bitRates.firstIndex(of: last.bitRate)
        else {
            return nil
        }
        let targetCount = Double(state.fps) * (maxBufferDuration / 2)
        let threshold = targetCount >= Double(Int.max) ? Int.max : Int(targetCount)
        let isUp = state.loadedCount > threshold
        if isUp != state.isPlayable {
            return nil
        }
        if isUp {
            if index < state.bitRates.endIndex - 1 {
                return (last.bitRate, state.bitRates[index + 1])
            }
        } else {
            if index > state.bitRates.startIndex {
                return (last.bitRate, state.bitRates[index - 1])
            }
        }
        return nil
    }

    ///  wanted video stream index, or nil for automatic selection
    /// - Parameter : video track
    /// - Returns: The index of the track
    open func wantedVideo(tracks _: [MediaPlayerTrack]) -> Int? {
        nil
    }

    /// wanted audio stream index, or nil for automatic selection
    /// - Parameter :  audio track
    /// - Returns: The index of the track
    open func wantedAudio(tracks _: [MediaPlayerTrack]) -> Int? {
        nil
    }

    open func videoFrameMaxCount(fps _: Float, naturalSize _: CGSize, isLive: Bool) -> UInt8 {
        isLive ? 4 : 16
    }

    open func audioFrameMaxCount(fps: Float, channelCount: Int) -> UInt8 {
        guard fps.isFinite, fps > 0, channelCount > 0 else { return 2 }
        let count = Double(fps.rounded(.towardZero)) * Double(channelCount) / 4
        return UInt8(min(Double(UInt8.max), max(2, count)))
    }

    static func boundedVideoFrameRate(_ fps: Float) -> Float {
        fps.isFinite ? min(240, max(1, fps)) : 24
    }

    /// customize dar
    /// - Parameters:
    ///   - sar: SAR(Sample Aspect Ratio)
    ///   - dar: PAR(Pixel Aspect Ratio)
    /// - Returns: DAR(Display Aspect Ratio)
    open func customizeDar(sar _: CGSize, par _: CGSize) -> CGSize? {
        nil
    }

    // 虽然只有iOS才支持PIP。但是因为AVSampleBufferDisplayLayer能够支持HDR10+。所以默认还是推荐用AVSampleBufferDisplayLayer
    open func isUseDisplayLayer() -> Bool {
        display == .plane
    }

    open func urlIO(log: String) {
        if log.starts(with: "Original list of addresses"), dnsStartTime == 0 {
            dnsStartTime = CACurrentMediaTime()
        } else if log.starts(with: "Starting connection attempt to"), tcpStartTime == 0 {
            tcpStartTime = CACurrentMediaTime()
        } else if log.starts(with: "Successfully connected to"), tcpConnectedTime == 0 {
            tcpConnectedTime = CACurrentMediaTime()
        }
    }

    private var idetTypeMap = [VideoInterlacingType: Int]()

    private static func videoFilterNames(in graph: String) -> [String] {
        var names = [String]()
        var start = graph.startIndex
        var quoted = false
        var escaped = false
        for index in graph.indices {
            let character = graph[index]
            if escaped {
                escaped = false
            } else if character == "\\" {
                escaped = true
            } else if character == "'" {
                quoted.toggle()
            } else if !quoted, character == "," || character == ";" {
                names.append(videoFilterName(graph[start..<index]))
                start = graph.index(after: index)
            }
        }
        names.append(videoFilterName(graph[start...]))
        return names
    }

    private static func videoFilterName(_ entry: Substring) -> String {
        var filter = entry.drop(while: \.isWhitespace)
        while filter.first == "[", let end = filter.firstIndex(of: "]") {
            filter = filter[filter.index(after: end)...].drop(while: \.isWhitespace)
        }
        return String(filter.prefix { !$0.isWhitespace && $0 != "=" && $0 != "@" && $0 != "[" })
    }

    /// Builds the per-frame video filter chain. Derived filters (rotation from
    /// the current item, yadif for an interlaced current item) are passed in by
    /// the decoder instead of being appended to the shared `videoFilters`: a
    /// playlist or retry reuses this options object, so a stored derived filter
    /// used to rotate/deinterlace the next item too.
    func videoFilterChain(softwareFrame: Bool, additional: [String] = []) -> String {
        videoFilterLock.withLock {
            var filters = storedVideoFilters
            var names = Set(filters.flatMap(Self.videoFilterNames))
            let additionalNames = additional.map(Self.videoFilterNames)
            if detectsInterlacing, softwareFrame,
               names.isDisjoint(with: ["idet", "yadif"]),
               additionalNames.joined().allSatisfy({ $0 != "idet" && $0 != "yadif" })
            {
                filters.append("idet")
                names.insert("idet")
            }
            for (filter, filterNames) in zip(additional, additionalNames) where !filter.isEmpty {
                if filterNames == ["idet"], names.contains("idet") {
                    continue
                }
                filters.append(filter)
                names.formUnion(filterNames)
            }
            return filters.joined(separator: ",")
        }
    }

    open func filter(log: String) {
        guard log.hasPrefix("Repeated Field:") else { return }
        for field in log.split(separator: ",") {
            let parts = field.split(separator: ":", maxSplits: 1)
            guard parts.count == 2, parts[0].trimmingCharacters(in: .whitespaces) == "Multi frame",
                  let type = VideoInterlacingType(rawValue: parts[1].trimmingCharacters(in: .whitespacesAndNewlines))
            else { continue }

            let detected = videoFilterLock.withLock { () -> VideoInterlacingType? in
                guard detectsInterlacing else { return nil }
                idetTypeMap[type, default: 0] += 1
                let tff = idetTypeMap[.tff, default: 0]
                let bff = idetTypeMap[.bff, default: 0]
                let progressive = idetTypeMap[.progressive, default: 0]
                let undetermined = idetTypeMap[.undetermined, default: 0]
                let result: VideoInterlacingType
                if progressive - tff - bff > 100 {
                    result = .progressive
                } else if bff - progressive > 100 {
                    result = .bff
                } else if tff - progressive > 100 {
                    result = .tff
                } else if undetermined - progressive - tff - bff > 100 {
                    result = .undetermined
                } else {
                    return nil
                }
                detectsInterlacing = false
                return result
            }
            if let detected {
                runOnMainThread { [weak self] in
                    self?.videoInterlacingType = detected
                }
            }
        }
    }

    open func sei(string: String) {
        KSLog("sei \(string)")
    }

    /**
            在创建解码器之前可以对KSOptions和assetTrack做一些处理。例如判断fieldOrder为tt或bb的话，那就自动加videofilters
     */
    open func process(assetTrack: some MediaPlayerTrack) {
        if assetTrack.mediaType == .video {
            // Only apply deinterlacing when the user enabled it: a stream whose
            // field order looks interlaced used to get 2x software yadif even
            // with 自动反交错 off, halving effective quality and CPU headroom.
            if autoDeInterlace, [FFmpegFieldOrder.bb, .bt, .tt, .tb].contains(assetTrack.fieldOrder) {
                // todo 先不要用yadif_videotoolbox，不然会crash。这个后续在看下要怎么解决
                // The derived filter and software-decode override live on this
                // track, not on the shared options. `options` is reused by a
                // retry and by every item of a playlist, so appending yadif or
                // flipping `hardwareDecode` here corrupted later playbacks.
                guard let track = assetTrack as? FFmpegAssetTrack else { return }
                track.forceSoftwareDecode = true
                let yadifMode = deinterlaceMode ?? KSOptions.yadifMode
                let existingOptionsFilters = videoFilters
                let addedYadif: Bool
                if track.additionalVideoFilters.contains(where: { $0.hasPrefix("yadif") })
                    || existingOptionsFilters.contains(where: { $0.hasPrefix("yadif") })
                {
                    addedYadif = false
                } else {
                    if KSOptions.deInterlaceAddIdet,
                       !track.additionalVideoFilters.contains(where: { $0.hasPrefix("idet") }),
                       !existingOptionsFilters.contains(where: { $0.hasPrefix("idet") })
                    {
                        track.additionalVideoFilters.append("idet")
                    }
                    track.additionalVideoFilters.append("yadif=mode=\(yadifMode):parity=-1:deint=1")
                    addedYadif = true
                }
                if addedYadif, yadifMode == 1 || yadifMode == 3 {
                    track.sourceFrameRate = assetTrack.nominalFrameRate
                    track.nominalFrameRate *= 2
                }
            }
        }
    }

    @MainActor
    open func updateVideo(refreshRate: Float, isDovi: Bool, formatDescription: CMFormatDescription?) {
        #if os(tvOS) || os(xrOS)
        /**
         快速更改preferredDisplayCriteria，会导致isDisplayModeSwitchInProgress变成true。
         例如退出一个视频，然后在3s内重新进入的话。所以不判断isDisplayModeSwitchInProgress了
         */
        guard let displayManager = UIApplication.shared.windows.first?.avDisplayManager,
              displayManager.isDisplayCriteriaMatchingEnabled
        else {
            return
        }
        if let dynamicRange = isDovi ? .dolbyVision : formatDescription?.dynamicRange {
            displayManager.preferredDisplayCriteria = AVDisplayCriteria(refreshRate: refreshRate, videoDynamicRange: dynamicRange.rawValue)
        }
        #endif
    }

    open func videoClockSync(main: KSClock, nextVideoTime: TimeInterval, fps: Double, frameCount: Int) -> (Double, ClockProcessType) {
        let fps = fps.isFinite && fps > 0 ? fps : 24
        let desire = main.getTime() - videoDelay
        let diff = nextVideoTime - desire
//        print("[video] video diff \(diff) nextVideoTime \(nextVideoTime) main \(main.time.seconds)")
        let lateFrameTolerance = (forceAVSync ? 2.0 : 4.0) / fps
        if diff >= 1 / fps / 2 {
            videoClockDelayCount = 0
            return (diff, .remain)
        } else {
            if diff < -lateFrameTolerance {
                videoClockDelayCount += 1
                let log = "[video] video delay=\(diff), clock=\(desire), delay count=\(videoClockDelayCount), frameCount=\(frameCount)"
                if frameCount == 1 {
                    if diff < -1, videoClockDelayCount % 10 == 0 {
                        KSLog("\(log) drop gop Packet")
                        return (diff, .dropGOPPacket)
                    } else if videoClockDelayCount % 5 == 0 {
                        KSLog("\(log) drop next frame")
                        return (diff, .dropNextFrame)
                    } else {
                        return (diff, .next)
                    }
                } else {
                    if diff < -8, videoClockDelayCount % 100 == 0 {
                        KSLog("\(log) seek video track")
                        return (diff, .seek)
                    }
                    if diff < -1, videoClockDelayCount % 10 == 0 {
                        KSLog("\(log) flush video track")
                        return (diff, .flush)
                    }
                    if videoClockDelayCount % 2 == 0 {
                        KSLog("\(log) drop next frame")
                        return (diff, .dropNextFrame)
                    } else {
                        return (diff, .next)
                    }
                }
            } else {
                videoClockDelayCount = 0
                return (diff, .next)
            }
        }
    }

    open func availableDynamicRange(_ contentRange: DynamicRange?) -> DynamicRange? {
        #if canImport(UIKit)
        let availableHDRModes = AVPlayer.availableHDRModes
        if let preferedDynamicRange = destinationDynamicRange {
            // value of 0 indicates that no HDR modes are supported.
            if availableHDRModes == AVPlayer.HDRMode(rawValue: 0) {
                return .sdr
            } else if availableHDRModes.contains(preferedDynamicRange.hdrMode) {
                return preferedDynamicRange
            } else if let contentRange,
                      availableHDRModes.contains(contentRange.hdrMode)
            {
                return contentRange
            } else if preferedDynamicRange != .sdr { // trying update to HDR mode
                return availableHDRModes.dynamicRange
            }
        }
        return contentRange
        #else
        return destinationDynamicRange ?? contentRange
        #endif
    }

    open func playerLayerDeinit() {
        #if os(tvOS) || os(xrOS)
        runOnMainThread {
            UIApplication.shared.windows.first?.avDisplayManager.preferredDisplayCriteria = nil
        }
        #endif
    }

    open func liveAdaptivePlaybackRate(loadingState _: LoadingState) -> Float? {
        nil
//        if loadingState.isFirst {
//            return nil
//        }
//        if loadingState.loadedTime > preferredForwardBufferDuration + 5 {
//            return 1.2
//        } else if loadingState.loadedTime < preferredForwardBufferDuration / 2 {
//            return 0.8
//        } else {
//            return 1
//        }
    }

    open func process(url _: URL) -> AbstractAVIOContext? {
        nil
    }
}

/// One place for the header hygiene every request path needs.
///
/// `referer`, `user_agent` and `headers` each end up in FFmpeg's `http`
/// options as raw request text, and the same values reach
/// AVURLAssetHTTPHeaderFieldsKey, where AVFoundation writes them into the
/// request head itself. Neither sink validates anything, so a caller who
/// controls a header value — a playlist URL's query string, an EPG-supplied
/// referer — could otherwise terminate the header block with a CRLF and append
/// fields of their choosing (request smuggling against the CDN, or against
/// whatever proxy sits between). This type is the single choke point: every
/// value that reaches either sink passes `sanitizedValue`, every pair passes
/// `isAllowed`.
public enum KSHTTPHeaderSanitizer {
    /// Accept printable ASCII and Latin-1 text. Validate before trimming so
    /// Unicode whitespace handling cannot hide a control or line separator.
    public static func sanitizedValue(_ value: String) -> String? {
        for scalar in value.unicodeScalars {
            switch scalar.value {
            case 0x20 ... 0x7E, 0xA0 ... 0xFF:
                continue
            default:
                return nil
            }
        }
        let trimmed = value.trimmingCharacters(in: CharacterSet(charactersIn: " "))
        return trimmed.isEmpty ? nil : trimmed
    }

    /// Merges the dedicated request fields with caller headers. Prefer a valid
    /// canonical spelling, then other spellings in a deterministic order.
    public static func playbackHeaders(_ headers: [String: String], userAgent: String, referer: String) -> [String: String] {
        var result = headers
        for (name, fallback) in [("User-Agent", userAgent), ("Referer", referer)] {
            let matches = headers.keys.filter { $0.lowercased() == name.lowercased() && isValidName($0) }.sorted()
            var value = headers[name].flatMap { sanitizedValue($0) }
            for key in matches {
                if let candidate = result.removeValue(forKey: key), value == nil {
                    value = sanitizedValue(candidate)
                }
            }
            result[name] = value ?? sanitizedValue(fallback)
        }
        return result
    }

    /// RFC 9110 §5.6.2 field names are tokens: no space, no `:`, no CTL. A
    /// name containing `:` or CRLF would let a caller build a second header
    /// line out of one dictionary entry.
    public static func isValidName(_ name: String) -> Bool {
        guard !name.isEmpty else { return false }
        return name.unicodeScalars.allSatisfy { scalar in
            switch scalar.value {
            case 0x30 ... 0x39, 0x41 ... 0x5A, 0x61 ... 0x7A:
                return true // DIGIT / ALPHA
            default:
                // tchar = "!" / "#" / "$" / "%" / "&" / "'" / "*" / "+" / "-"
                //       / "." / "^" / "_" / "`" / "|" / "~"
                return tcharScalars.contains(scalar.value)
            }
        }
    }

    private static let tcharScalars: Set<UInt32> = Set(
        "!#$%&'*+-.^_`|~".unicodeScalars.map(\.value)
    )

    /// Headers that carry the framing of the HTTP message itself, or that
    /// manage the connection rather than the resource. A caller who can set
    /// these can make the player's request mean something other than what the
    /// bytes on the wire say it means (a forged `Content-Length` desynchronizes
    /// the stream, `Host` retargets the request), so they are refused even with
    /// a well-formed name and value.
    public static let blockedNames: Set<String> = [
        "host", "content-length", "transfer-encoding", "connection", "keep-alive",
        "proxy-connection", "proxy-authorization", "proxy-authenticate", "te",
        "trailer", "upgrade", "expect",
    ]

    static func sanitizedValue(_ value: String, for name: String) -> String? {
        guard isValidName(name), !blockedNames.contains(name.lowercased()) else { return nil }
        return sanitizedValue(value)
    }

    /// Streaming transports and the protocols that serve their nested resources.
    public static let remoteProtocols = "http,https,tcp,tls,udp,rtp,rtsp,rtsps,rtmp,rtmps,srt,mms,mmsh,mmst,crypto,httpproxy,data"

    /// Local media and the protocols for encrypted and inline resources.
    public static let localProtocols = "file,crypto,data"

    /// The strict list for a URL: a `file:` URL is local playback, anything
    /// else is treated as remote even when its scheme is unknown.
    public static func protocolWhitelist(for url: URL) -> String {
        url.isFileURL ? localProtocols : remoteProtocols
    }

    public struct HTTPOrigin: Equatable, Hashable, Sendable {
        public let scheme: String
        public let host: String
        public let port: Int
    }

    /// Canonical HTTP(S) origin `(scheme, normalized host, effective port)`.
    /// Returns `nil` for non-HTTP(S) URLs or URLs without a host.
    public static func canonicalOrigin(for url: URL) -> HTTPOrigin? {
        guard let components = URLComponents(url: url, resolvingAgainstBaseURL: true),
              let rawScheme = components.scheme?.lowercased(),
              rawScheme == "http" || rawScheme == "https",
              let rawHost = components.host, !rawHost.isEmpty
        else {
            return nil
        }
        var normalizedHost = rawHost.lowercased()
        if normalizedHost.hasPrefix("["), normalizedHost.hasSuffix("]"), normalizedHost.count > 2 {
            normalizedHost = String(normalizedHost.dropFirst().dropLast())
        }
        let defaultPort = rawScheme == "https" ? 443 : 80
        let effectivePort = components.port ?? defaultPort
        return HTTPOrigin(scheme: rawScheme, host: normalizedHost, port: effectivePort)
    }

    public static func isSameOrigin(_ lhs: URL, _ rhs: URL) -> Bool {
        guard let left = canonicalOrigin(for: lhs), let right = canonicalOrigin(for: rhs) else {
            return false
        }
        return left == right
    }

    /// Non-credential headers safe to forward across HTTP origins.
    private static let crossOriginSafeHeaderNames: Set<String> = [
        "user-agent", "accept", "accept-language", "accept-encoding",
    ]

    /// Filters CRLF/LF-delimited FFmpeg `headers` lines down to headers safe
    /// for cross-origin hops, reporting whether any origin-scoped header
    /// (`Authorization`, `Cookie`, `Referer`, custom API keys, etc.) was found.
    static func filterCrossOriginHeaders(_ rawHeaders: String) -> (filtered: String?, strippedAny: Bool) {
        var kept = [String]()
        var strippedAny = false
        for rawLine in rawHeaders.split(whereSeparator: \.isNewline) {
            let line = String(rawLine)
            guard !line.trimmingCharacters(in: .whitespaces).isEmpty else { continue }
            guard let colon = line.firstIndex(of: ":") else {
                strippedAny = true
                continue
            }
            let name = line[..<colon].trimmingCharacters(in: .whitespaces).lowercased()
            if crossOriginSafeHeaderNames.contains(name) {
                kept.append(line)
            } else {
                strippedAny = true
            }
        }
        guard !kept.isEmpty else { return (nil, strippedAny) }
        return (kept.joined(separator: "\r\n") + "\r\n", strippedAny)
    }
}

public enum VideoInterlacingType: String {
    case tff
    case bff
    case progressive
    case undetermined
}

public extension KSOptions {
    static var firstPlayerType: MediaPlayerProtocol.Type = KSAVPlayer.self
    static var secondPlayerType: MediaPlayerProtocol.Type? = KSMEPlayer.self
    /// 最低缓存视频时间
    static var preferredForwardBufferDuration = 3.0
    /// 最大缓存视频时间
    static var maxBufferDuration = 30.0
    /// 是否开启秒开
    static var isSecondOpen = false
    /// 开启精确seek
    static var isAccurateSeek = false
    /// Applies to short videos only
    static var isLoopPlay = false
    /// 是否自动播放，默认true
    static var isAutoPlay = true
    /// seek完是否自动播放
    static var isSeekedAutoPlay = true
    static var hardwareDecode = true
    // 默认不用自研的硬解，因为有些视频的AVPacket的pts顺序是不对的，只有解码后的AVFrame里面的pts是对的。
    static var asynchronousDecompression = false
    static var isPipPopViewController = false
    static var canStartPictureInPictureAutomaticallyFromInline = true
    static var preferredFrame = true
    static var useSystemHTTPProxy = false
    /// 日志级别
    static var logLevel = LogLevel.warning
    static var logger: LogHandler = OSLog(lable: "KSPlayer")
    internal static func deviceCpuCount() -> Int {
        var ncpu = UInt(0)
        var len: size_t = MemoryLayout.size(ofValue: ncpu)
        sysctlbyname("hw.ncpu", &ncpu, &len, nil, 0)
        return Int(ncpu)
    }

    static func setAudioSession() {
        #if os(macOS)
//        try? AVAudioSession.sharedInstance().setRouteSharingPolicy(.longFormAudio)
        #else
        var category = AVAudioSession.sharedInstance().category
        if category != .playAndRecord {
            category = .playback
        }
        #if os(tvOS)
        try? AVAudioSession.sharedInstance().setCategory(category, mode: .moviePlayback, policy: .longFormAudio)
        #else
        try? AVAudioSession.sharedInstance().setCategory(category, mode: .moviePlayback, policy: .longFormVideo)
        #endif
        try? AVAudioSession.sharedInstance().setActive(true)
        #endif
    }

    #if !os(macOS)
    static func isSpatialAudioEnabled(channelCount _: AVAudioChannelCount) -> Bool {
        if #available(tvOS 15.0, iOS 15.0, *) {
            let isSpatialAudioEnabled = AVAudioSession.sharedInstance().currentRoute.outputs.contains { $0.isSpatialAudioEnabled }
            try? AVAudioSession.sharedInstance().setSupportsMultichannelContent(isSpatialAudioEnabled)
            return isSpatialAudioEnabled
        } else {
            return false
        }
    }

    static func outputNumberOfChannels(channelCount: AVAudioChannelCount) -> AVAudioChannelCount {
        let maximumOutputNumberOfChannels = AVAudioChannelCount(AVAudioSession.sharedInstance().maximumOutputNumberOfChannels)
        let preferredOutputNumberOfChannels = AVAudioChannelCount(AVAudioSession.sharedInstance().preferredOutputNumberOfChannels)
        let isSpatialAudioEnabled = isSpatialAudioEnabled(channelCount: channelCount)
        let isUseAudioRenderer = KSOptions.audioPlayerType == AudioRendererPlayer.self
        KSLog("[audio] maximumOutputNumberOfChannels: \(maximumOutputNumberOfChannels), preferredOutputNumberOfChannels: \(preferredOutputNumberOfChannels), isSpatialAudioEnabled: \(isSpatialAudioEnabled), isUseAudioRenderer: \(isUseAudioRenderer) ")
        let maxRouteChannelsCount = AVAudioSession.sharedInstance().currentRoute.outputs.compactMap {
            $0.channels?.count
        }.max() ?? 2
        KSLog("[audio] currentRoute max channels: \(maxRouteChannelsCount)")
        var channelCount = channelCount
        if channelCount > 2 {
            let minChannels = min(maximumOutputNumberOfChannels, channelCount)
            #if os(tvOS) || targetEnvironment(simulator)
            if !(isUseAudioRenderer && isSpatialAudioEnabled) {
                // 不要用maxRouteChannelsCount来判断，有可能会不准。导致多音道设备也返回2（一开始播放一个2声道，就容易出现），也不能用outputNumberOfChannels来判断，有可能会返回2
//                channelCount = AVAudioChannelCount(min(AVAudioSession.sharedInstance().outputNumberOfChannels, maxRouteChannelsCount))
                channelCount = minChannels
            }
            #else
            // iOS 外放是会自动有空间音频功能，但是蓝牙耳机有可能没有空间音频功能或者把空间音频给关了，。所以还是需要处理。
            if !isSpatialAudioEnabled {
                channelCount = minChannels
            }
            #endif
        } else {
            channelCount = 2
        }
        // 不在这里设置setPreferredOutputNumberOfChannels,因为这个方法会在获取音轨信息的时候，进行调用。
        KSLog("[audio] outputNumberOfChannels: \(AVAudioSession.sharedInstance().outputNumberOfChannels) output channelCount: \(channelCount)")
        return channelCount
    }
    #endif
}

public enum LogLevel: Int32, CustomStringConvertible {
    case panic = 0
    case fatal = 8
    case error = 16
    case warning = 24
    case info = 32
    case verbose = 40
    case debug = 48
    case trace = 56

    public var description: String {
        switch self {
        case .panic:
            return "panic"
        case .fatal:
            return "fault"
        case .error:
            return "error"
        case .warning:
            return "warning"
        case .info:
            return "info"
        case .verbose:
            return "verbose"
        case .debug:
            return "debug"
        case .trace:
            return "trace"
        }
    }
}

public extension LogLevel {
    var logType: OSLogType {
        switch self {
        case .panic, .fatal:
            return .fault
        case .error:
            return .error
        case .warning:
            return .debug
        case .info, .verbose, .debug:
            return .info
        case .trace:
            return .default
        }
    }
}

public protocol LogHandler {
    @inlinable
    func log(level: LogLevel, message: CustomStringConvertible, file: String, function: String, line: UInt)
}

public class OSLog: LogHandler {
    public let label: String
    public init(lable: String) {
        label = lable
    }

    @inlinable
    public func log(level: LogLevel, message: CustomStringConvertible, file: String, function: String, line: UInt) {
        os_log(level.logType, "%@ %@: %@:%d %@ | %@", level.description, label, file, line, function, message.description)
    }
}

public class FileLog: LogHandler {
    public let fileHandle: FileHandle
    public let formatter = DateFormatter()
    public init(fileHandle: FileHandle) {
        self.fileHandle = fileHandle
        formatter.dateFormat = "MM-dd HH:mm:ss.SSSSSS"
    }

    @inlinable
    public func log(level: LogLevel, message: CustomStringConvertible, file: String, function: String, line: UInt) {
        let string = String(format: "%@ %@ %@:%d %@ | %@\n", formatter.string(from: Date()), level.description, file, line, function, message.description)
        if let data = string.data(using: .utf8) {
            fileHandle.write(data)
        }
    }
}

@inlinable
public func KSLog(_ error: @autoclosure () -> Error, file: String = #file, function: String = #function, line: UInt = #line) {
    KSLog(level: .error, error().localizedDescription, file: file, function: function, line: line)
}

@inlinable
public func KSLog(level: LogLevel = .warning, _ message: @autoclosure () -> CustomStringConvertible, file: String = #file, function: String = #function, line: UInt = #line) {
    if level.rawValue <= KSOptions.logLevel.rawValue {
        let fileName = (file as NSString).lastPathComponent
        KSOptions.logger.log(level: level, message: message(), file: fileName, function: function, line: line)
    }
}

@inlinable
public func KSLog(level: LogLevel = .warning, dso: UnsafeRawPointer = #dsohandle, _ message: StaticString, _ args: CVarArg...) {
    if level.rawValue <= KSOptions.logLevel.rawValue {
        os_log(level.logType, dso: dso, message, args)
    }
}

public extension Array {
    func toDictionary<Key: Hashable>(with selectKey: (Element) -> Key) -> [Key: Element] {
        var dict = [Key: Element]()
        forEach { element in
            dict[selectKey(element)] = element
        }
        return dict
    }
}

public struct KSClock: Sendable {
    public private(set) var lastMediaTime = CACurrentMediaTime()
    public internal(set) var position = Int64(0)
    public internal(set) var time = CMTime.zero {
        didSet {
            lastMediaTime = CACurrentMediaTime()
        }
    }

    func getTime() -> TimeInterval {
        time.seconds + CACurrentMediaTime() - lastMediaTime
    }

    /// Starts a new extrapolation window without changing the media time.
    /// Called when playback resumes: the audio clock freezes while paused or
    /// buffering, so the first display ticks after resume would otherwise
    /// extrapolate the whole pause and make the video clock jump backwards.
    mutating func reanchor(at now: CFTimeInterval = CACurrentMediaTime()) {
        lastMediaTime = now
    }
}
