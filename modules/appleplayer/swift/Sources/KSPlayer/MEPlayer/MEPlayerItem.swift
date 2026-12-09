//
//  MEPlayerItem.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//

import AVFoundation
import Darwin
import FFmpegKit
import Libavcodec
import Libavfilter
import Libavformat
import Libavutil
import os
import Security

public final class MEPlayerItem: @unchecked Sendable {
    public static func resolveIsLiveStream(explicitLive: Bool, duration: TimeInterval, isSeekable: Bool) -> Bool {
        explicitLive || duration == 0 || !isSeekable
    }

    @discardableResult
    public static func updateLiveStreamClassification(
        options: KSOptions,
        duration: TimeInterval,
        isSeekable: Bool
    ) -> Bool {
        let resolved = resolveIsLiveStream(
            explicitLive: options.explicitLiveStream,
            duration: duration,
            isSeekable: isSeekable
        )
        options.isLiveStream = resolved
        return resolved
    }

    public struct ProbedStreamSummary: Sendable, Equatable {
        public let isVideo: Bool
        public let isAudio: Bool
        public let isAttachedPic: Bool
        public let width: Int32
        public let height: Int32
        public let pixelFormat: Int32

        public init(
            isVideo: Bool,
            isAudio: Bool,
            isAttachedPic: Bool = false,
            width: Int32 = 0,
            height: Int32 = 0,
            pixelFormat: Int32 = AV_PIX_FMT_NONE.rawValue
        ) {
            self.isVideo = isVideo
            self.isAudio = isAudio
            self.isAttachedPic = isAttachedPic
            self.width = width
            self.height = height
            self.pixelFormat = pixelFormat
        }
    }

    public static let fastProbeMaxBytes: Int64 = 1_000_000
    public static let fallbackProbeBytes: Int64 = 16_000_000
    public static let fallbackAnalyzeDuration: Int64 = 3_000_000

    public static func shouldFetchHLSDiscontinuitySchedule(
        isHLS: Bool,
        isLiveStream: Bool,
        hasHLSDiscontinuity: Bool
    ) -> Bool {
        guard isHLS else { return false }
        if isLiveStream && !hasHLSDiscontinuity {
            return false
        }
        return true
    }

    public static func shouldRetryFastProbe(
        probesize: Int64?,
        alreadyRetried: Bool,
        findStreamInfoResult: Int32,
        streams: [ProbedStreamSummary]
    ) -> Bool {
        guard !alreadyRetried else { return false }
        guard let probesize, probesize > 0, probesize <= fastProbeMaxBytes else { return false }
        if findStreamInfoResult != 0 {
            return true
        }
        let usableStreams = streams.filter { ($0.isVideo && !$0.isAttachedPic) || $0.isAudio }
        if usableStreams.isEmpty {
            return true
        }
        let videoStreams = usableStreams.filter(\.isVideo)
        if !videoStreams.isEmpty {
            let hasIncompleteVideo = videoStreams.contains {
                $0.width <= 0 || $0.height <= 0 || $0.pixelFormat == AV_PIX_FMT_NONE.rawValue
            }
            if hasIncompleteVideo {
                return true
            }
        }
        return false
    }

    private static func probedStreamSummaries(from formatCtx: UnsafeMutablePointer<AVFormatContext>) -> [ProbedStreamSummary] {
        let count = Int(formatCtx.pointee.nb_streams)
        guard count > 0, let streamsPtr = formatCtx.pointee.streams else { return [] }
        var summaries = [ProbedStreamSummary]()
        summaries.reserveCapacity(count)
        for index in 0 ..< count {
            guard let stream = streamsPtr[index], let codecpar = stream.pointee.codecpar else { continue }
            let codecType = codecpar.pointee.codec_type
            let isVideo = codecType == AVMEDIA_TYPE_VIDEO
            let isAudio = codecType == AVMEDIA_TYPE_AUDIO
            let isAttachedPic = (stream.pointee.disposition & AV_DISPOSITION_ATTACHED_PIC) != 0
            summaries.append(ProbedStreamSummary(
                isVideo: isVideo,
                isAudio: isAudio,
                isAttachedPic: isAttachedPic,
                width: codecpar.pointee.width,
                height: codecpar.pointee.height,
                pixelFormat: codecpar.pointee.format
            ))
        }
        return summaries
    }
    private let url: URL
    private let options: KSOptions
    private let operationQueue = OperationQueue()
    private let condition = NSCondition()
    private let bytesLock = NSLock()
    private var hlsTimeline = HLSPresentationTimeline() // Demux thread only.
    private var hlsDiscontinuities: [CMTime] = []
    private var hlsSchedule: HLSPlaylistSchedule? // Demux thread only.
    private var hlsScheduleURL: URL? // Demux thread only.
    private var hlsScheduleStart: TimeInterval = 0 // Demux thread only.
    private var hlsScheduleIsComplete = false // Demux thread only.
    private var hlsScheduleRefreshTime: CFTimeInterval = 0 // Demux thread only.
    private let hlsIOOpenTracker = HLSIOOpenTracker()
    private var savedIOOpen: HLSIOOpenFunction? // Open thread only.
    private var savedIOClose2: HLSIOClose2Function? // Open thread only.
    private var hasHLSDiscontinuity = false
    private let clocks = OSAllocatedUnfairLock(initialState: (
        video: KSClock(), audio: KSClock(), audioStalled: true, videoPlayback: VideoPlaybackClock()
    ))
    /// Leaf lock for flags read from FFmpeg's interrupt callback and the
    /// CoreAudio render thread, which must never block on `condition`.
    private let flags = OSAllocatedUnfairLock(initialState: (
        ioInterruptRequested: false, seeking: false, seekID: UInt64(0), codecFinishPending: UInt64?.none
    ))
    /// Consecutive `av_read_frame` errors that have not been retried away yet.
    /// Demux thread only: reset on open, on seek, and on any successful read.
    private var consecutiveReadErrors = 0
    /// Packets left before the demux thread re-snapshots `metadata`.
    /// Demux thread only.
    private var metadataRefreshBudget = 32
    /// Guarded by `condition`; computed once on the demux thread so the main
    /// thread never dereferences `formatCtx` while close frees it.
    private var cachedSeekable = false
    /// Live streams: when the audio track fails or carries no data, buffering
    /// follows video alone instead of waiting forever. Main thread only.
    private var liveAudioSilentSince: CFTimeInterval?
    private var isAudioIgnoredForBuffering = false
    private var ioBytesRead: Int64 = 0
    private var packetBytesRead: Int64 = 0
    private var pendingPacketBytes: Int64 = 0
    private var pendingPacketCount: Int = 0
    private var formatCtx: UnsafeMutablePointer<AVFormatContext>?
    // libavformat may clear formatCtx on open failure. Custom I/O and its
    // callback owner still belong to the demux queue until closeInput().
    private var customIO: CustomIOContext?
    // Recorder lock also guards the stream snapshot used by callers outside
    // the demux queue. Those callers must never walk the live input context.
    private let recorderLock = NSLock()
    private var recordingTracks = [FFmpegAssetTrack]()
    private var outputHeaderWritten = false
    private var outputFormatCtx: UnsafeMutablePointer<AVFormatContext>?
    private var outputPacket: UnsafeMutablePointer<AVPacket>?
    private var streamMapping = [Int: Int]()
    private var openOperation: BlockOperation?
    private var readOperation: BlockOperation?
    private var closeOperation: BlockOperation?
    private var seekingCompletionHandler: ((Bool) -> Void)?
    private var seekRequestID: UInt64 = 0
    /// Monotonic epoch bumped on every seek and seamless-loop rewind. Stamped
    /// onto demuxed packets (and inherited by in-band CEA-608 packets) so
    /// flushed tracks drop stale in-flight packets from earlier epochs.
    /// Guarded by `condition`.
    private var timelineEpoch: UInt64 = 1
    /// Single logical in-band CEA-608 track shared across all video variants of
    /// this item so adaptive/manual video switches preserve caption selection.
    /// Reference guarded by `condition`.
    private var closedCaptionsRegistry = ClosedCaptionsRegistry()
    private var seekFlushPending = false
    /// Snapshot of `formatCtx->metadata`, rebuilt on the demux thread. Reading
    /// `formatCtx?.pointee.metadata` from `DynamicInfo` raced the demux thread
    /// (which may rewrite it) and shutdown (which frees it).
    private var metadataSnapshot = [String: String]()
    /// Guards `metadataSnapshot`.
    private var metadataLock = NSLock()
    /// Video `trackID` -> best audio `trackID` for adaptively matched streams.
    /// Computed once in `createCodec` on the open thread, because
    /// `av_find_best_stream` walks the whole `AVFormatContext` and must never
    /// run on the main thread while close can free it.
    private var bestAudioForVideo = [Int32: Int32]()
    private var hasManualAudioSelection = false // guarded by condition
    // Read and updated together under condition.
    private var isFirst = true
    private var isSeek = false
    private var allPlayerItemTracks = [PlayerItemTrackProtocol]()
    private var maxFrameDuration = 10.0
    /// Guards the published track/chapter snapshot. The open thread builds a
    /// new set and publishes it in one step, so main-thread readers never
    /// observe a half-rebuilt array or an unsynchronized optional reference
    /// write (a Swift `Array` CoW race can free a buffer under the reader).
    private let trackLock = NSLock()
    private var storedVideoAudioTracks = [PlayerItemTrackProtocol]()
    private var storedVideoTrack: SyncPlayerItemTrack<VideoVTBFrame>?
    private var storedAudioTrack: SyncPlayerItemTrack<AudioFrame>?
    private var storedChapters = [Chapter]()
    private var videoAudioTracks: [PlayerItemTrackProtocol] {
        get { trackLock.withLock { storedVideoAudioTracks } }
        set { trackLock.withLock { storedVideoAudioTracks = newValue } }
    }
    private var videoTrack: SyncPlayerItemTrack<VideoVTBFrame>? {
        get { trackLock.withLock { storedVideoTrack } }
        set { trackLock.withLock { storedVideoTrack = newValue } }
    }
    var isHardwareDecoding: Bool { videoTrack?.isHardwareDecoding ?? false }
    private var audioTrack: SyncPlayerItemTrack<AudioFrame>? {
        get { trackLock.withLock { storedAudioTrack } }
        set { trackLock.withLock { storedAudioTrack = newValue } }
    }
    private var selectionGeneration: UInt64 = 0 // guarded by condition
    private var _assetTracks = [FFmpegAssetTrack]()
    var assetTracks: [FFmpegAssetTrack] { condition.withLock { _assetTracks } }
    private var assetTrackMap = [Int32: FFmpegAssetTrack]()
    private var videoAdaptation: VideoAdaptationState?
    private var videoDisplayCount = 0
    private var seekByBytes = false
    private var lastVideoDisplayTime = CACurrentMediaTime()
    public var chapters: [Chapter] { trackLock.withLock { storedChapters } }
    public var currentPlaybackTime: TimeInterval {
        condition.withLock { (mainClock().time - startTime).seconds }
    }

    private var seekTime = TimeInterval(0)
    private var hasCompletedExplicitSeek = false // guarded by condition
    private var discardSeekPreroll = false
    private var startTime = CMTime.zero
    public private(set) var duration: TimeInterval = 0
    public private(set) var fileSize: Double = 0
    public private(set) var naturalSize = CGSize.zero
    /// Always mutated with `condition` held. Mirrors the interrupt decision
    /// into `ioInterruptRequested` for FFmpeg's interrupt callback.
    private var state = MESourceState.idle {
        didSet {
            let interrupt: Bool
            switch state {
            case .finished, .closed, .failed:
                interrupt = true
            default:
                interrupt = false
            }
            flags.withLock {
                $0.ioInterruptRequested = interrupt
                $0.seeking = state == .seeking
            }
        }
    }

    // `condition` guards the timer reference and the closed state together.
    // Only the main thread schedules, updates, or invalidates the timer itself.
    private var capacityTimer: Timer?

    lazy var dynamicInfo = DynamicInfo { [weak self] in
        // metadata可能会实时变化。所以把它放在DynamicInfo里面
        // The demux thread snapshots formatCtx->metadata under metadataLock;
        // reading the AVFormatContext directly from here raced both the demux
        // thread and shutdown's avformat_close_input.
        guard let self else { return [:] }
        self.metadataLock.lock()
        defer { self.metadataLock.unlock() }
        return self.metadataSnapshot
    } bytesRead: { [weak self] in
        guard let self else { return 0 }
        self.bytesLock.lock()
        defer { self.bytesLock.unlock() }
        return max(self.ioBytesRead, self.packetBytesRead)
    } audioBitrate: { [weak self] in
        MEPlayerItem.bitsPerSecond(self?.audioTrack?.bitrate ?? 0)
    } videoBitrate: { [weak self] in
        MEPlayerItem.bitsPerSecond(self?.videoTrack?.bitrate ?? 0)
    }

    /// bitsPerSecond converts a bytes-per-second estimate to bits per second
    /// without trapping. A non-finite/stale estimate used to reach `Int(_:)`,
    /// which crashes on NaN/infinity.
    private static func bitsPerSecond(_ bytesPerSecond: Double) -> Int {
        let bits = 8 * bytesPerSecond
        guard bits.isFinite else { return 0 }
        let rounded = bits.rounded()
        return Int(exactly: rounded) ?? (rounded < 0 ? .min : .max)
    }

    /// Rebuilds `metadataSnapshot` from the live context. Demux thread only:
    /// it dereferences `formatCtx`, which the main thread must never touch.
    private func refreshMetadataSnapshot() {
        let snapshot = toDictionary(formatCtx?.pointee.metadata)
        metadataLock.lock()
        metadataSnapshot = snapshot
        metadataLock.unlock()
    }

    private static var onceInitial: Void = {
        avformat_network_init()
        av_log_set_callback { ptr, level, format, args in
            guard let format else {
                return
            }
            var isFilterLog = false
            if let ptr {
                // The first member of an AVClass-enabled struct is a
                // `const AVClass *`, which may legitimately be NULL.
                if let avclass = ptr.assumingMemoryBound(to: UnsafePointer<AVClass>?.self).pointee {
                    isFilterLog = avclass == avfilter_get_class()
                }
            }
            // Skip formatting on hot decode/demux threads when the log level is
            // filtered out.
            let httpStatus = strncmp(format, "HTTP error ", 11) == 0 ? DemuxHTTPStatus.current : nil
            let hlsTag = strcmp(format, "Skip ('%s')\n") == 0 ? DemuxHTTPStatus.current : nil
            guard isFilterLog || httpStatus != nil || hlsTag != nil || level <= KSOptions.logLevel.rawValue else {
                return
            }
            // Format with C printf semantics: FFmpeg format strings use C
            // conversions (%s with char*, %"PRId64"...) that NSString(format:)
            // misinterprets and can crash on.
            let log: String = withUnsafeTemporaryAllocation(of: CChar.self, capacity: 1024) { buffer in
                guard let base = buffer.baseAddress else {
                    return String(cString: format)
                }
                base.initialize(to: 0)
                guard let args, vsnprintf(base, buffer.count, format, args) >= 0 else {
                    return String(cString: format)
                }
                return String(cString: base)
            }
            if let httpStatus {
                httpStatus.code = PlaybackHTTPError.statusCode(in: log)
            }
            if log == "Skip ('#EXT-X-DISCONTINUITY')\n" {
                hlsTag?.hasHLSDiscontinuity = true
            }
            guard isFilterLog || level <= KSOptions.logLevel.rawValue else { return }
            if isFilterLog, let ptr {
                let context = ptr.assumingMemoryBound(to: AVFilterContext.self).pointee
                if let opaque = context.graph?.pointee.opaque {
                    let options = Unmanaged<KSOptions>.fromOpaque(opaque).takeUnretainedValue()
                    options.filter(log: log)
                }
            }
            // 找不到解码器
            if log.hasPrefix("parser not found for codec") {
                KSLog(level: .error, log)
            }
            KSLog(level: LogLevel(rawValue: level) ?? .warning, log)
        }
    }()

    weak var delegate: MEPlayerDelegate?
    public init(url: URL, options: KSOptions) {
        self.url = url
        self.options = options
        operationQueue.name = "KSPlayer_" + String(describing: self).components(separatedBy: ".").last!
        operationQueue.maxConcurrentOperationCount = 1
        operationQueue.qualityOfService = .userInteractive
        _ = MEPlayerItem.onceInitial
    }

    deinit {
        invalidateCapacityTimer()
    }

    func select(track: some MediaPlayerTrack) -> Bool {
        let tracks = assetTracks
        if track.mediaType == .audio {
            guard tracks.contains(where: { $0 === track }) else { return false }
            // Re-selecting the current audio also pins it against adaptation.
            condition.withLock { hasManualAudioSelection = true }
        }
        guard !track.isEnabled else { return false }
        if let assetTrack = track as? FFmpegAssetTrack, assetTrack.mediaType == .video {
            // Configure per-stream filters (rotation, YADIF) and software-decode
            // overrides BEFORE enabling the track so its decoder cannot be
            // created without them.
            configureVideoTrack(assetTrack)
            let rotation = assetTrack.rotation
            naturalSize = abs(rotation - 90) <= 1 || abs(rotation - 270) <= 1
                ? assetTrack.naturalSize.reverse : assetTrack.naturalSize
        }
        if track.mediaType == .subtitle {
            var subtitleTracks = [FFmpegAssetTrack]()
            var seen = Set<ObjectIdentifier>()
            for candidate in tracks {
                let sub: FFmpegAssetTrack? = candidate.mediaType == .subtitle ? candidate : candidate.closedCaptionsTrack
                if let sub, seen.insert(ObjectIdentifier(sub)).inserted {
                    subtitleTracks.append(sub)
                }
            }
            if let sharedCC = sharedClosedCaptionsTrack, seen.insert(ObjectIdentifier(sharedCC)).inserted {
                subtitleTracks.append(sharedCC)
            }
            guard subtitleTracks.contains(where: { $0 === track }) else { return false }
            for candidate in subtitleTracks {
                candidate.isEnabled = (candidate === track)
            }
        } else {
            for candidate in tracks where candidate.mediaType == track.mediaType {
                candidate.isEnabled = (candidate === track)
            }
        }
        guard let assetTrack = track as? FFmpegAssetTrack else { return false }
        if assetTrack.mediaType == .video {
            findBestAudio(videoTrack: assetTrack)
        } else if assetTrack.mediaType == .subtitle {
            if assetTrack.isImageSubtitle {
                if !options.isSeekImageSubtitle {
                    return false
                }
            } else {
                return false
            }
        }
        if seekable, !options.isLiveStream {
            seek(time: currentPlaybackTime) { _ in }
            return true
        }
        // Both audio streams use the same decode queue. Drop the old stream's
        // buffered audio, leaving the video queue and demux position intact.
        if assetTrack.mediaType == .audio {
            let epoch = condition.withLock { timelineEpoch }
            audioTrack?.flushDecodedFrames(seekTarget: 0, onPresentationTimeline: false, timelineEpoch: epoch)
            return true
        }
        return false
    }
}

// MARK: private functions

extension MEPlayerItem {
    private func fail(_ error: NSError, duringRead: Bool = false) {
        condition.lock()
        guard state != .closed, state != .failed, !(duringRead && state == .seeking) else {
            condition.unlock()
            return
        }
        state = .failed
        condition.broadcast()
        condition.unlock()
        delegate?.sourceDidFailed(self, error: error)
        setTimerFireDate(.distantFuture)
    }

    func isClosed() -> Bool {
        condition.lock()
        let closed = (state == .closed)
        condition.unlock()
        return closed
    }

    /// Whether this item was already asked to open. A retry must replace such
    /// an item instead of reopening it, because its serial operation queue can
    /// still be blocked behind a failed reader.
    var hasStarted: Bool {
        condition.withLock { state != .idle }
    }

    fileprivate func isIOInterrupted() -> Bool {
        flags.withLock { $0.ioInterruptRequested }
    }

    var sharedClosedCaptionsTrack: FFmpegAssetTrack? {
        condition.withLock { closedCaptionsRegistry }.track
    }

    /// Snapshot of demux-fed tracks (`allPlayerItemTracks`), excluding
    /// video-decoder-fed closed-caption tracks that continue receiving packets
    /// after demux EOF.
    private func demuxTracksSnapshot() -> [PlayerItemTrackProtocol] {
        condition.withLock { allPlayerItemTracks }
    }

    /// Snapshot of dynamically discovered in-band closed-caption decode tracks,
    /// deduplicated across adaptive video variants.
    private func closedCaptionTracksSnapshot() -> [PlayerItemTrackProtocol] {
        let (assets, registry) = condition.withLock { (_assetTracks, closedCaptionsRegistry) }
        var result = [PlayerItemTrackProtocol]()
        var seen = Set<ObjectIdentifier>()
        if let subtitle = registry.track?.subtitle, seen.insert(ObjectIdentifier(subtitle)).inserted {
            result.append(subtitle)
        }
        for asset in assets {
            if let subtitle = asset.closedCaptionsTrack?.subtitle, seen.insert(ObjectIdentifier(subtitle)).inserted {
                result.append(subtitle)
            }
        }
        return result
    }

    /// Snapshot of the track list; it is replaced on the open thread while the
    /// main thread (seek/shutdown) and the close thread iterate it. Includes
    /// any dynamically discovered in-band closed-caption tracks so seeks,
    /// loops, and shutdown stay synchronized with video/audio tracks.
    private func tracksSnapshot() -> [PlayerItemTrackProtocol] {
        let demuxTracks = demuxTracksSnapshot()
        let closedCaptions = closedCaptionTracksSnapshot()
        return closedCaptions.isEmpty ? demuxTracks : demuxTracks + closedCaptions
    }

    private func setTimerFireDate(_ date: Date) {
        runOnMainThread { [weak self] in
            guard let self else { return }
            self.condition.withLock {
                guard self.state != .closed else { return }
                if let timer = self.capacityTimer {
                    timer.fireDate = date
                } else if date != .distantFuture {
                    let timer = Timer(timeInterval: 0.05, repeats: true) { [weak self] _ in
                        guard let self, !self.isClosed() else { return }
                        self.codecDidChangeCapacity()
                    }
                    timer.fireDate = date
                    RunLoop.main.add(timer, forMode: .common)
                    self.capacityTimer = timer
                }
            }
        }
    }

    private func invalidateCapacityTimer() {
        let timer = condition.withLock {
            let timer = capacityTimer
            capacityTimer = nil
            return timer
        }
        guard let timer else { return }
        runOnMainThread {
            timer.invalidate()
        }
    }

    func readClocks() -> (video: KSClock, audio: KSClock) {
        clocks.withLock { ($0.video, $0.audio) }
    }

    private func updateClocks(videoTime: CMTime, audioTime: CMTime) {
        clocks.withLock {
            $0.video.time = videoTime
            $0.audio.time = audioTime
            $0.videoPlayback.reset()
        }
    }

    private func setAudioStalled(_ stalled: Bool) {
        clocks.withLock {
            guard $0.audioStalled != stalled else { return }
            $0.audioStalled = stalled
            if stalled {
                $0.videoPlayback.reset(to: $0.videoPlayback.lastVideoTime)
            }
        }
    }

    func setVideoPlaybackRate(_ rate: Float) {
        // The clock extrapolates with this rate on every read; a NaN or
        // non-positive value would make every reported time NaN.
        guard rate.isFinite, rate > 0 else { return }
        clocks.withLock { $0.videoPlayback.setRate(Double(rate), at: CACurrentMediaTime()) }
    }

    func setVideoPlaybackRunning(_ running: Bool) {
        let now = CACurrentMediaTime()
        clocks.withLock {
            $0.videoPlayback.setRunning(running, at: now)
            // Both KSClock values extrapolate from `lastMediaTime`. While the
            // engine is paused or buffering neither clock is refreshed, so on
            // resume the first display ticks would add the whole pause to the
            // media time and flush the video queue. Start a fresh window.
            if running {
                $0.video.reanchor(at: now)
                $0.audio.reanchor(at: now)
            }
        }
    }

    // The serial demux queue owns formatCtx and samples it while it is alive.
    private func updateBytesRead(packetSize: Int64 = 0, force: Bool = true) {
        pendingPacketBytes += packetSize
        if packetSize > 0 {
            pendingPacketCount += 1
        }
        guard force || pendingPacketCount >= 32 else { return }
        let delta = pendingPacketBytes
        pendingPacketBytes = 0
        pendingPacketCount = 0
        bytesLock.lock()
        let ioBytes = formatCtx?.pointee.pb?.pointee.bytes_read ?? 0
        ioBytesRead = max(ioBytesRead, ioBytes)
        packetBytesRead += delta
        bytesLock.unlock()
    }

    private func closeInput() {
        recorderLock.withLock {
            closeOutputFormatContextLocked(writeTrailer: true)
            recordingTracks.removeAll()
        }
        if formatCtx != nil {
            formatCtx?.pointee.opaque = nil
            formatCtx?.pointee.io_open = savedIOOpen
            formatCtx?.pointee.io_close2 = savedIOClose2
        }
        hlsIOOpenTracker.clearOpenContexts()
        avformat_close_input(&formatCtx)
        savedIOOpen = nil
        savedIOClose2 = nil
        customIO = nil
    }

    private func openThread() {
        let httpStatus = DemuxHTTPStatus.begin()
        defer { httpStatus.end() }
        pendingPacketBytes = 0
        pendingPacketCount = 0
        consecutiveReadErrors = 0
        bytesLock.lock()
        ioBytesRead = 0
        packetBytesRead = 0
        bytesLock.unlock()
        // A retry after a mid-stream error reopens the source while the
        // previous attempt's tracks still hold packets, frames and decoders.
        // Detach them atomically here, on the serial open queue, and tear each
        // one down so retrying never leaks the prior decode pipeline.
        let (previousTracks, previousRegistry) = condition.withLock { () -> ([PlayerItemTrackProtocol], ClosedCaptionsRegistry) in
            let previousTracks = allPlayerItemTracks
            let previousRegistry = closedCaptionsRegistry
            allPlayerItemTracks = []
            closedCaptionsRegistry = ClosedCaptionsRegistry()
            timelineEpoch = 1
            isFirst = true
            isSeek = false
            hasCompletedExplicitSeek = false
            return (previousTracks, previousRegistry)
        }
        previousTracks.forEach { $0.shutdown() }
        previousRegistry.reset()
        assetTracks.forEach { track in
            track.closedCaptionsRegistry = nil
            track.closedCaptionsTrack?.detachStream()
            track.closedCaptionsTrack?.subtitle?.shutdown()
            track.closedCaptionsTrack = nil
            track.detachStream()
        }
        var attemptProbesize = options.probesize
        var attemptMaxAnalyzeDuration = options.maxAnalyzeDuration
        var dropFastProbeCaps = false
        var didRetryFastProbe = false
        while true {
            closeInput()
            guard !isClosed() else {
                return
            }
            formatCtx = avformat_alloc_context()
            guard let formatCtx else {
                fail(NSError(errorCode: .formatCreate))
                return
            }
            var interruptCB = AVIOInterruptCB()
            interruptCB.opaque = Unmanaged.passUnretained(self).toOpaque()
            interruptCB.callback = { ctx -> Int32 in
                guard let ctx else {
                    return 0
                }
                let formatContext = Unmanaged<MEPlayerItem>.fromOpaque(ctx).takeUnretainedValue()
                return formatContext.isIOInterrupted() ? 1 : 0
            }
            formatCtx.pointee.interrupt_callback = interruptCB
            // Observe every URL FFmpeg opens through this context (the input and
            // HLS child playlists) so the discontinuity schedule is resolved from
            // the rendition FFmpeg actually plays, after redirects too. The hook
            // is installed before the input opens; `opaque` is the documented
            // user-data slot for this call.
            hlsIOOpenTracker.reset()
            savedIOOpen = formatCtx.pointee.io_open
            savedIOClose2 = formatCtx.pointee.io_close2
            formatCtx.pointee.opaque = Unmanaged.passUnretained(self).toOpaque()
            formatCtx.pointee.io_open = hlsTrackedIOOpen
            formatCtx.pointee.io_close2 = hlsTrackedIOClose2
            setHttpProxy()
            if let source = options.process(url: url) {
                guard let io = CustomIOContext(source: source) else {
                    source.close()
                    closeInput()
                    fail(.init(errorCode: .formatCreate))
                    return
                }
                customIO = io
                formatCtx.pointee.pb = io.context
                formatCtx.pointee.flags |= AVFMT_FLAG_CUSTOM_IO
            }
            var inputOpts = options.inputFormatOptions(for: url)
            if dropFastProbeCaps {
                inputOpts.removeValue(forKey: "fpsprobesize")
                inputOpts.removeValue(forKey: "probesize")
            }
            var avOptions = inputOpts.avOptions
            let urlString: String
            if url.isFileURL {
                urlString = url.path
            } else {
                urlString = url.absoluteString
            }
            var result = avformat_open_input(&self.formatCtx, urlString, nil, &avOptions)
            av_dict_free(&avOptions)
            updateBytesRead()
            guard !isClosed() else {
                closeInput()
                return
            }
            guard result == 0 else {
                fail(.init(errorCode: .formatOpenInput, avErrorCode: result, httpStatus: httpStatus.code))
                closeInput()
                return
            }
            options.openTime = CACurrentMediaTime()
            formatCtx.pointee.flags |= AVFMT_FLAG_GENPTS
            if options.nobuffer {
                formatCtx.pointee.flags |= AVFMT_FLAG_NOBUFFER
            }
            if let probesize = attemptProbesize {
                formatCtx.pointee.probesize = probesize
            }
            if let maxAnalyzeDuration = attemptMaxAnalyzeDuration {
                formatCtx.pointee.max_analyze_duration = maxAnalyzeDuration
            }
            httpStatus.code = 0
            result = avformat_find_stream_info(formatCtx, nil)
            updateBytesRead()
            guard !isClosed() else {
                closeInput()
                return
            }
            let probedStreams = result == 0 ? Self.probedStreamSummaries(from: formatCtx) : []
            if httpStatus.code == 0,
               Self.shouldRetryFastProbe(
                   probesize: attemptProbesize,
                   alreadyRetried: didRetryFastProbe,
                   findStreamInfoResult: result,
                   streams: probedStreams
               )
            {
                didRetryFastProbe = true
                attemptProbesize = Self.fallbackProbeBytes
                attemptMaxAnalyzeDuration = Self.fallbackAnalyzeDuration
                dropFastProbeCaps = true
                continue
            }
            guard result == 0 else {
                fail(.init(errorCode: .formatFindStreamInfo, avErrorCode: result, httpStatus: httpStatus.code))
                closeInput()
                return
            }
            break
        }
        guard let formatCtx = self.formatCtx else {
            return
        }
        // FIXME: hack, ffplay maybe should not use avio_feof() to test for the end
        formatCtx.pointee.pb?.pointee.eof_reached = 0
        let flags = formatCtx.pointee.iformat.pointee.flags
        maxFrameDuration = flags & AVFMT_TS_DISCONT == AVFMT_TS_DISCONT ? 10.0 : 3600.0
        options.findTime = CACurrentMediaTime()
        options.formatName = String(cString: formatCtx.pointee.iformat.pointee.name)
        let isHLS = options.formatName == "hls"
        seekByBytes = (flags & AVFMT_NO_BYTE_SEEK == 0) && (flags & AVFMT_TS_DISCONT != 0) && options.formatName != "ogg"
        if formatCtx.pointee.start_time != Int64.min {
            condition.withLock {
                startTime = CMTime(value: formatCtx.pointee.start_time, timescale: AV_TIME_BASE)
                updateClocks(videoTime: startTime, audioTime: startTime)
            }
        }
        duration = TimeInterval(max(formatCtx.pointee.duration, 0)) / TimeInterval(AV_TIME_BASE)
        // HLS seeks by segment timestamp even when the playlist has no known
        // duration (EVENT) or its transport does not support byte ranges.
        let ioIsSeekable = formatCtx.pointee.pb.map { $0.pointee.seekable > 0 } ?? true
        let demuxerIsSeekable = formatCtx.pointee.ctx_flags & AVFMTCTX_UNSEEKABLE == 0
        let isSeekable = options.formatName == "hls" ? demuxerIsSeekable : ioIsSeekable
        condition.withLock {
            cachedSeekable = isSeekable
        }
        Self.updateLiveStreamClassification(
            options: options,
            duration: duration,
            isSeekable: isSeekable
        )
        fileSize = Double(formatCtx.pointee.bit_rate) * duration / 8
        createCodec(formatCtx: formatCtx)
        // Resolve the discontinuity schedule after the codec selection: the
        // selected video/audio stream names the master variant FFmpeg will
        // actually read, so its media playlist supplies the schedule instead
        // of an arbitrary first variant. Normal playback (startPlayTime == 0)
        // never seeks, so only this initial timeline can anchor a forward
        // jump. The schedule also covers a master reached through redirects,
        // an unavailable first variant, or custom AVIO with HTTP child
        // playlists.
        if isHLS {
            let isCustomIO = formatCtx.pointee.flags & AVFMT_FLAG_CUSTOM_IO != 0
            let resolution: HLSDiscontinuityResolution
            if Self.shouldFetchHLSDiscontinuitySchedule(
                isHLS: isHLS,
                isLiveStream: options.isLiveStream,
                hasHLSDiscontinuity: httpStatus.hasHLSDiscontinuity
            ) {
                resolution = hlsDiscontinuitySchedule(
                    formatCtx.pointee.pb, url: url, options: options,
                    isCustomIO: isCustomIO
                )
            } else {
                // Clean live HLS startup: avoid extra startup network fetches
                // while still extracting any playlist already buffered by FFmpeg
                // and preserving `hlsScheduleURL` with `hlsScheduleIsComplete = false`
                // so `#EXT-X-DISCONTINUITY` tags appended later in the live
                // stream refresh and re-anchor timestamps cleanly.
                resolution = hlsLocalDiscontinuitySchedule(
                    formatCtx.pointee.pb, url: url, isCustomIO: isCustomIO
                )
            }
            hlsSchedule = resolution.schedule
            hlsScheduleURL = resolution.mediaPlaylistURL
            hlsScheduleIsComplete = resolution.schedule?.isComplete ?? (resolution.mediaPlaylistURL == nil)
            if let schedule = resolution.schedule {
                hlsScheduleStart = schedule.startPosition(liveStartIndex: hlsLiveStartIndex())
                hlsDiscontinuities = schedule.discontinuityPositions(relativeTo: hlsScheduleStart)
                    .map { CMTime(seconds: $0) }
            } else {
                hlsScheduleStart = 0
                hlsDiscontinuities = []
            }
        } else {
            hlsSchedule = nil
            hlsScheduleURL = nil
            hlsScheduleIsComplete = true
            hlsScheduleStart = 0
            hlsDiscontinuities = []
        }
        let playlistOrigin: CMTime? = formatCtx.pointee.start_time != Int64.min
            ? CMTime(value: formatCtx.pointee.start_time, timescale: AV_TIME_BASE) : nil
        hlsTimeline = HLSPresentationTimeline(discontinuities: hlsDiscontinuities,
                                              playlistOrigin: playlistOrigin)
        hasHLSDiscontinuity = isHLS && (httpStatus.hasHLSDiscontinuity || !hlsDiscontinuities.isEmpty)
        // Snapshot the container metadata while still on the open thread, so
        // DynamicInfo never has to dereference formatCtx.
        refreshMetadataSnapshot()
        var newChapters = [Chapter]()
        if formatCtx.pointee.nb_chapters > 0 {
            newChapters.reserveCapacity(Int(formatCtx.pointee.nb_chapters))
            for i in 0 ..< formatCtx.pointee.nb_chapters {
                if let chapter = formatCtx.pointee.chapters[Int(i)]?.pointee {
                    let timeBase = Timebase(chapter.time_base)
                    let start = timeBase.cmtime(for: chapter.start).seconds
                    let end = timeBase.cmtime(for: chapter.end).seconds
                    let metadata = toDictionary(chapter.metadata)
                    let title = metadata["title"] ?? ""
                    newChapters.append(Chapter(start: start, end: end, title: title))
                }
            }
        }
        // Publish the whole array in one locked step. Incremental mutation on
        // the open thread raced main-thread readers (Swift Array CoW buffers
        // are not atomic), and a reopened item without chapters kept the old
        // source's list.
        trackLock.withLock { storedChapters = newChapters }

        let tracks = assetTracks
        guard videoTrack != nil || audioTrack != nil else {
            tracks.forEach { $0.detachStream() }
            closeInput()
            fail(NSError(errorCode: .videoTracksUnplayable))
            return
        }
        recorderLock.withLock { recordingTracks = tracks }
        if let outputURL = options.outputURL {
            startRecord(url: outputURL)
        }
        condition.lock()
        let wasClosed = (state == .closed)
        if !wasClosed {
            state = .opened
        }
        condition.unlock()
        // The close operation waits for openThread, then detaches the
        // published tracks before freeing their streams.
        guard !wasClosed else { return }
        delegate?.sourceDidOpened(self)
        read()
    }

    func startRecord(url: URL) {
        recorderLock.withLock {
            guard !isClosed(), !recordingTracks.isEmpty else { return }
            closeOutputFormatContextLocked(writeTrailer: true)
            defer {
                if !outputHeaderWritten {
                    closeOutputFormatContextLocked(writeTrailer: false)
                }
            }

            let filename = url.isFileURL ? url.path : url.absoluteString
            var ret = avformat_alloc_output_context2(&outputFormatCtx, nil, nil, filename)
            guard ret >= 0, let outputFormatCtx, let format = outputFormatCtx.pointee.oformat else {
                KSLog(NSError(errorCode: .formatOutputCreate, avErrorCode: ret))
                return
            }

            let audio = recordingTracks.first { $0.mediaType == .audio && $0.isEnabled }
            let video = recordingTracks.first { $0.mediaType == .video && $0.isEnabled }
            // FFmpeg uses the ipod muxer for .m4v and .m4a files.
            let movFamily = ["mp4", "mov", "ipod", "3gp", "ismv"]
                .contains(String(cString: format.pointee.name))
            for track in recordingTracks {
                if track.mediaType == .audio && track !== audio { continue }
                if track.mediaType == .video && track !== video { continue }
                if track.mediaType == .subtitle {
                    // Stream copy preserves packet framing. MOV_TEXT requires length-prefixed samples.
                    let codec = track.codecpar.pointee.codec_id
                    if movFamily && codec != AV_CODEC_ID_MOV_TEXT { continue }
                    guard avformat_query_codec(format, codec, FF_COMPLIANCE_NORMAL) > 0 else { continue }
                }
                let inputIndex = Int(track.trackID)
                guard let stream = avformat_new_stream(outputFormatCtx, nil),
                      let parameters = stream.pointee.codecpar else {
                    KSLog(NSError(errorCode: .formatOutputCreate))
                    return
                }
                let outputIndex = Int(stream.pointee.index)
                ret = avcodec_parameters_copy(parameters, track.codecpar)
                guard ret >= 0 else {
                    KSLog(NSError(errorCode: .formatOutputCreate, avErrorCode: ret))
                    return
                }
                parameters.pointee.codec_tag = parameters.pointee.codec_id == AV_CODEC_ID_HEVC
                    ? CMFormatDescription.MediaSubType.hevc.rawValue.bigEndian : 0
                streamMapping[inputIndex] = outputIndex
            }

            if format.pointee.flags & AVFMT_NOFILE == 0 {
                ret = avio_open(&outputFormatCtx.pointee.pb, filename, AVIO_FLAG_WRITE)
                guard ret >= 0 else {
                    KSLog(NSError(errorCode: .formatOutputCreate, avErrorCode: ret))
                    return
                }
            }
            outputPacket = av_packet_alloc()
            guard outputPacket != nil else {
                KSLog(NSError(errorCode: .formatOutputCreate))
                return
            }
            ret = avformat_write_header(outputFormatCtx, nil)
            guard ret >= 0 else {
                KSLog(NSError(errorCode: .formatWriteHeader, avErrorCode: ret))
                return
            }
            outputHeaderWritten = true
        }
    }

    private func closeOutputFormatContextLocked(writeTrailer: Bool) {
        if let outputFormatCtx {
            if writeTrailer, outputHeaderWritten {
                av_write_trailer(outputFormatCtx)
            }
            if let format = outputFormatCtx.pointee.oformat, format.pointee.flags & AVFMT_NOFILE == 0 {
                avio_closep(&outputFormatCtx.pointee.pb)
            }
            avformat_free_context(outputFormatCtx)
            self.outputFormatCtx = nil
        }
        av_packet_free(&outputPacket)
        outputHeaderWritten = false
        streamMapping.removeAll()
    }

    private func writeRecordedPacket(_ packet: UnsafeMutablePointer<AVPacket>) {
        recorderLock.withLock {
            let index = Int(packet.pointee.stream_index)
            guard outputHeaderWritten, let outputFormatCtx, let outputPacket, let formatCtx,
                  let outputIndex = streamMapping[index], index >= 0, index < Int(formatCtx.pointee.nb_streams),
                  let inputTimebase = formatCtx.pointee.streams[index]?.pointee.time_base,
                  let outputTimebase = outputFormatCtx.pointee.streams[outputIndex]?.pointee.time_base
            else { return }
            guard av_packet_ref(outputPacket, packet) >= 0 else { return }
            outputPacket.pointee.stream_index = Int32(outputIndex)
            av_packet_rescale_ts(outputPacket, inputTimebase, outputTimebase)
            outputPacket.pointee.pos = -1
            if av_interleaved_write_frame(outputFormatCtx, outputPacket) < 0 {
                KSLog("can not av_interleaved_write_frame")
            }
        }
    }

    private func createCodec(formatCtx: UnsafeMutablePointer<AVFormatContext>) {
        var newPlayerItemTracks = [PlayerItemTrackProtocol]()
        assetTrackMap.removeAll(keepingCapacity: true)
        videoAdaptation = nil
        // Build the new track set as locals and publish it once at the end.
        // Mutating the published properties one by one let main-thread readers
        // observe a half-built state and raced their ARC/Array accesses.
        var newVideoTrack: SyncPlayerItemTrack<VideoVTBFrame>?
        var newAudioTrack: SyncPlayerItemTrack<AudioFrame>?
        var newVideoAudioTracks = [PlayerItemTrackProtocol]()
        var bestAudioForVideo = [Int32: Int32]()
        let ccRegistry = ClosedCaptionsRegistry()
        let initialEpoch = condition.withLock { timelineEpoch }
        ccRegistry.setMinimumTimelineEpoch(initialEpoch)
        let assetTracks: [FFmpegAssetTrack] = (0 ..< Int(formatCtx.pointee.nb_streams)).compactMap { i in
            if let coreStream = formatCtx.pointee.streams[i] {
                coreStream.pointee.discard = AVDISCARD_ALL
                if let assetTrack = FFmpegAssetTrack(stream: coreStream, containerStartTime: startTime, selectionChanged: { [weak self] in
                    guard let self else { return }
                    self.condition.withLock { self.selectionGeneration &+= 1 }
                }) {
                    if assetTrack.mediaType == .video {
                        assetTrack.closedCaptionsRegistry = ccRegistry
                    } else if assetTrack.mediaType == .subtitle {
                        let subtitle = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
                        subtitle.timestampsMayDiscontinue = formatCtx.pointee.iformat.pointee.flags & AVFMT_TS_DISCONT != 0
                        assetTrack.subtitle = subtitle
                        newPlayerItemTracks.append(subtitle)
                    }
                    assetTrack.seekByBytes = seekByBytes
                    return assetTrack
                }
            }
            return nil
        }
        for track in assetTracks {
            assetTrackMap[track.trackID] = track
        }
        var videoIndex: Int32 = -1
        if !options.videoDisable {
            let videos = assetTracks.filter { $0.mediaType == .video }
            let wantedStreamNb: Int32
            if !videos.isEmpty, let index = options.wantedVideo(tracks: videos) {
                wantedStreamNb = videos[index].trackID
            } else {
                wantedStreamNb = -1
            }
            videoIndex = av_find_best_stream(formatCtx, AVMEDIA_TYPE_VIDEO, wantedStreamNb, -1, nil, 0)
            // Configure every selectable video stream before playback starts so
            // switching to another video track (manual or adaptive) creates its
            // decoder with its rotation/deinterlacing filters and software-decode
            // override already applied.
            for video in videos {
                configureVideoTrack(video)
            }
            if let first = videos.first(where: { $0.trackID == videoIndex }) {
                first.isEnabled = true
                let rotation = first.rotation
                naturalSize = abs(rotation - 90) <= 1 || abs(rotation - 270) <= 1 ? first.naturalSize.reverse : first.naturalSize
                let frameCapacity = options.videoFrameMaxCount(fps: first.nominalFrameRate, naturalSize: naturalSize, isLive: options.isLiveStream)
                let track = options.syncDecodeVideo ? SyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: frameCapacity, options: options) : AsyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: frameCapacity, options: options)
                track.timestampsMayDiscontinue = formatCtx.pointee.iformat.pointee.flags & AVFMT_TS_DISCONT != 0
                track.delegate = self
                newPlayerItemTracks.append(track)
                newVideoTrack = track
                if !first.isAttachedPicture {
                    newVideoAudioTracks.append(track)
                }
                let isAdaptive = options.formatName.split(separator: ",").contains {
                    $0 == "hls" || $0 == "applehttp" || $0 == "dash"
                }
                if options.videoAdaptable, isAdaptive, !first.isAttachedPicture, first.bitRate > 0 {
                    let bitRates = Set(videos.filter { !$0.isAttachedPicture && $0.bitRate > 0 }.map(\.bitRate))
                    if bitRates.count > 1 {
                        let bitRateState = VideoAdaptationState.BitRateState(bitRate: first.bitRate, time: CACurrentMediaTime())
                        videoAdaptation = VideoAdaptationState(bitRates: bitRates.sorted(), duration: duration, fps: first.nominalFrameRate, bitRateStates: [bitRateState])
                    }
                }
            }
        }

        let audios = assetTracks.filter { $0.mediaType == .audio }
        let wantedStreamNb: Int32
        if !audios.isEmpty, let index = options.wantedAudio(tracks: audios) {
            wantedStreamNb = audios[index].trackID
        } else {
            wantedStreamNb = -1
        }
        let index = av_find_best_stream(formatCtx, AVMEDIA_TYPE_AUDIO, wantedStreamNb, videoIndex, nil, 0)
        // Precompute the video -> best-audio mapping for every adaptable
        // variant here, on the open thread. A mid-playback adaptation uses it
        // instead of calling av_find_best_stream from the main thread.
        if options.videoAdaptable, videoAdaptation != nil {
            for video in assetTracks where video.mediaType == .video {
                let best = av_find_best_stream(formatCtx, AVMEDIA_TYPE_AUDIO, -1, video.trackID, nil, 0)
                if best >= 0 {
                    bestAudioForVideo[video.trackID] = best
                }
            }
        }
        if let first = audios.first(where: {
            index >= 0 ? $0.trackID == index : true
        }), first.codecpar.pointee.codec_id != AV_CODEC_ID_NONE {
            first.isEnabled = true
            options.process(assetTrack: first)
            // 音频要比较所有的音轨，因为truehd的fps是1200，跟其他的音轨差距太大了
            let fps = audios.map(\.nominalFrameRate).max() ?? 44
            let frameCapacity = options.audioFrameMaxCount(fps: fps, channelCount: Int(first.audioDescriptor?.audioFormat.channelCount ?? 2))
            let track = options.syncDecodeAudio ? SyncPlayerItemTrack<AudioFrame>(mediaType: .audio, frameCapacity: frameCapacity, options: options) : AsyncPlayerItemTrack<AudioFrame>(mediaType: .audio, frameCapacity: frameCapacity, options: options)
            track.timestampsMayDiscontinue = formatCtx.pointee.iformat.pointee.flags & AVFMT_TS_DISCONT != 0
            track.delegate = self
            newPlayerItemTracks.append(track)
            newAudioTrack = track
            newVideoAudioTracks.append(track)
            setAudioStalled(false)
        } else if let newVideoTrack, newVideoAudioTracks.isEmpty {
            newVideoAudioTracks.append(newVideoTrack)
        }
        condition.lock()
        _assetTracks = assetTracks
        self.bestAudioForVideo = bestAudioForVideo
        closedCaptionsRegistry = ccRegistry
        allPlayerItemTracks = newPlayerItemTracks
        trackLock.withLock {
            storedVideoTrack = newVideoTrack
            storedAudioTrack = newAudioTrack
            storedVideoAudioTracks = newVideoAudioTracks
        }
        condition.unlock()
    }

    private func read() {
        let operation = BlockOperation { [weak self] in
            guard let self else { return }
            Thread.current.name = (self.operationQueue.name ?? "") + "_read"
            Thread.current.stackSize = KSOptions.stackSize
            self.readThread()
        }
        operation.queuePriority = .veryHigh
        operation.qualityOfService = .userInteractive
        // Publish and enqueue atomically with respect to shutdown(): either
        // shutdown sees this operation (and makes close depend on it) or the
        // read never starts on a closed item.
        condition.lock()
        defer { condition.unlock() }
        guard state != .closed else { return }
        readOperation = operation
        operationQueue.addOperation(operation)
    }

    private func readThread() {
        let httpStatus = DemuxHTTPStatus.begin()
        defer {
            hlsTimeline.clearPendingSubtitles()
            httpStatus.end()
        }
        condition.lock()
        let isOpened = (state == .opened)
        condition.unlock()
        if isOpened {
            seekToInitialPlaybackTime()
            condition.lock()
            let becameReading = (state == .opened)
            if becameReading {
                state = .reading
            }
            condition.unlock()
            if becameReading {
                setTimerFireDate(.distantPast)
            }
        }
        guard !isClosed() else { return }
        tracksSnapshot().forEach { $0.decode() }
        var appliedSelection: UInt64?
        while true {
            condition.lock()
            while state == .paused || (state == .seeking && seekFlushPending) {
                condition.wait()
            }
            let currentState = state
            let seekToTime = seekTime
            let discardPreroll = discardSeekPreroll
            let requestID = seekRequestID
            let seekEpoch = timelineEpoch
            let selection = selectionGeneration
            condition.unlock()
            guard currentState == .seeking || currentState == .reading else {
                break
            }
            if selection != appliedSelection {
                for track in assetTrackMap.values { track.applyStreamSelection() }
                appliedSelection = selection
            }
            if currentState == .seeking {
                let clocks = readClocks()
                let clockTime = mainClock().time.seconds
                var seekFlags = options.seekFlags
                let byteSeek: (position: Int64, bitRate: Int64)?
                if seekByBytes {
                    seekFlags |= AVSEEK_FLAG_BYTE
                    var position = clocks.video.position
                    if position < 0 {
                        position = clocks.audio.position
                    }
                    if position < 0, let io = formatCtx?.pointee.pb {
                        position = avio_tell(io)
                    }
                    byteSeek = (position, formatCtx?.pointee.bit_rate ?? 0)
                } else {
                    byteSeek = nil
                }
                let replayTimeline = hlsSeekNeedsPreroll(to: seekToTime)
                let (seekMin, timeStamp, seekMax) = demuxSeekParameters(
                    to: seekToTime, start: startTime.seconds, clock: clockTime, byteSeek: byteSeek,
                    allowPreroll: discardPreroll || options.isAccurateSeek
                )
                // can not seek to key frame
                let seekStartTime = CACurrentMediaTime()
                var result = replayTimeline
                    ? av_seek_frame(formatCtx, -1, startTime.value, AVSEEK_FLAG_BACKWARD)
                    : avformat_seek_file(formatCtx, -1, seekMin, timeStamp, seekMax, seekFlags)
                // When seeking before the beginning of the file, and seeking fails,
                // try again without the backwards flag to make it seek to the
                // beginning.
                if result < 0, !replayTimeline, seekFlags & AVSEEK_FLAG_BACKWARD == AVSEEK_FLAG_BACKWARD {
                    KSLog("seek to \(seekToTime) failed. seekFlags remove BACKWARD")
                    // Only this retry drops the flag. Mutating `options.seekFlags`
                    // here permanently disabled backward seeking for every later
                    // seek in the session.
                    seekFlags &= ~AVSEEK_FLAG_BACKWARD
                    result = avformat_seek_file(formatCtx, -1, seekMin, timeStamp, seekMax, seekFlags)
                }
                updateBytesRead()
                // A new position starts a clean slate for transient read errors.
                consecutiveReadErrors = 0
                KSLog("seek to \(seekToTime) spend Time: \(CACurrentMediaTime() - seekStartTime)")
                condition.lock()
                let isClosedNow = (state == .closed)
                let seekChanged = (requestID != seekRequestID)
                condition.unlock()
                if isClosedNow {
                    break
                }
                if seekChanged {
                    continue
                }
                let succeeded = result >= 0
                let soughtTime = startTime + CMTime(seconds: seekToTime)
                if succeeded {
                    if options.formatName == "hls" {
                        // EVENT/live playlists keep growing; pick up tagged
                        // boundaries added since the item opened before the
                        // timeline restarts.
                        refreshHLSDiscontinuitySchedule(options: options)
                    }
                    // Keep the known playlist origin and discontinuity
                    // schedule across every seek. A direct seek lands after
                    // the playlist start, so its first packet DTS cannot
                    // rebuild the origin; a replay starts at the beginning
                    // and learns it from the first packet.
                    hlsTimeline.restart(discontinuities: hlsDiscontinuities,
                                        preferPlaylistOrigin: !replayTimeline)
                    let registry = condition.withLock { closedCaptionsRegistry }
                    registry.setMinimumTimelineEpoch(seekEpoch)
                    for track in tracksSnapshot() {
                        if replayTimeline {
                            // Filter every track (including subtitles) on the
                            // reconstructed presentation timeline across the
                            // HLS discontinuity boundary.
                            track.flushDecodedFrames(seekTarget: soughtTime.seconds, onPresentationTimeline: true, timelineEpoch: seekEpoch)
                        } else if discardPreroll, track.mediaType == .audio || track.mediaType == .video {
                            // Filter both playback tracks before their bounded queues
                            // can fill with data decoded from the earlier keyframe.
                            track.flushDecodedFrames(seekTarget: soughtTime.seconds, onPresentationTimeline: false, timelineEpoch: seekEpoch)
                        } else {
                            let target = options.isAccurateSeek ? soughtTime.seconds : 0
                            track.flushDecodedFrames(seekTarget: target, onPresentationTimeline: false, timelineEpoch: seekEpoch)
                        }
                    }
                }
                condition.lock()
                let becameReading = state == .seeking && requestID == seekRequestID
                let completionHandler = becameReading ? seekingCompletionHandler : nil
                if becameReading {
                    seekingCompletionHandler = nil
                    if succeeded {
                        isSeek = true
                        hasCompletedExplicitSeek = true
                        updateClocks(videoTime: soughtTime, audioTime: soughtTime)
                        setAudioStalled(audioTrack == nil)
                    }
                    state = .reading
                }
                condition.unlock()
                if let completionHandler {
                    DispatchQueue.main.async {
                        completionHandler(succeeded)
                    }
                }
                if becameReading {
                    setTimerFireDate(.distantPast)
                }
            } else if !autoreleasepool(invoking: { readNextPacket(httpStatus: httpStatus) }) {
                break
            }
        }
    }

    private func hlsSeekNeedsPreroll(to target: TimeInterval) -> Bool {
        guard hasHLSDiscontinuity, target > 0, duration == 0 || target < duration else { return false }
        // FFmpeg selects the playlist segment using EXTINF, then rejects
        // packets whose raw DTS is below that same timestamp. A reset segment
        // can have no such packets. Seek to the known initial timestamp epoch
        // and apply the requested cutoff on the reconstructed timeline.
        return hlsDiscontinuities.first.map { target >= $0.seconds } ?? true
    }

    private func seekToInitialPlaybackTime() {
        let startPlayTime = options.startPlayTime
        guard startPlayTime.isFinite, startPlayTime > 0 else { return }
        let timestamp = startTime + CMTime(seconds: startPlayTime)
        guard timestamp.seconds.isFinite else { return }

        // An HLS playlist with a discontinuity can restart PTS in its second
        // segment. Seeking to the absolute media time makes FFmpeg pick the
        // segment by EXTINF and then reject every packet whose raw timestamp
        // is below that target, draining straight to EOF without a frame.
        // Resolve the discontinuity epoch from the container start the same
        // way the explicit seek path does, then trim on the reconstructed
        // presentation timeline so the resume lands inside the right segment.
        let replayTimeline = hlsSeekNeedsPreroll(to: startPlayTime)
        let byteSeek: (position: Int64, bitRate: Int64)? = seekByBytes
            ? (formatCtx?.pointee.pb.map(avio_tell) ?? 0, formatCtx?.pointee.bit_rate ?? 0)
            : nil
        let (seekMin, target, seekMax) = demuxSeekParameters(
            to: startPlayTime, start: startTime.seconds, clock: startTime.seconds, byteSeek: byteSeek
        )
        let seekFlags = seekByBytes ? AVSEEK_FLAG_BYTE : 0
        let seekStartTime = CACurrentMediaTime()
        let result = replayTimeline
            ? av_seek_frame(formatCtx, -1, startTime.value, AVSEEK_FLAG_BACKWARD)
            : avformat_seek_file(formatCtx, -1, seekMin, target, seekMax, seekFlags)
        if result >= 0 {
            // A replay starts at the playlist origin; a direct resume lands
            // inside the first segment, where the first packet after the
            // seek is not the origin. Rebuild the origin from the container
            // start for the latter so a later forward jump stays anchored.
            hlsTimeline.restart(discontinuities: hlsDiscontinuities,
                                preferPlaylistOrigin: !replayTimeline)
            if replayTimeline {
                // The same presentation-timeline preroll cutoff the explicit
                // seek applies: drop decoded frames and subtitle cues from the
                // earlier epoch before they reach the render queues, trimming
                // audio at sample resolution.
                let initialEpoch = condition.withLock { timelineEpoch }
                for track in tracksSnapshot() {
                    track.flushDecodedFrames(seekTarget: timestamp.seconds, onPresentationTimeline: true, timelineEpoch: initialEpoch)
                }
                condition.withLock { hasCompletedExplicitSeek = true }
            }
            updateClocks(videoTime: timestamp, audioTime: timestamp)
        }
        KSLog("start PlayTime: \(timestamp.seconds) spend Time: \(CACurrentMediaTime() - seekStartTime) result: \(result)")
    }

    private func dispatchHLSSubtitlePackets(_ packets: [(Packet, HLSPresentationTimeline.PacketOffset)]) {
        for (subtitlePacket, mapped) in packets {
            guard subtitlePacket.assetTrack.isEnabled else { continue }
            subtitlePacket.presentationOffset = mapped.offset
            subtitlePacket.startsTimestampDiscontinuity = mapped.startsDiscontinuity
            subtitlePacket.assetTrack.subtitle?.putPacket(packet: subtitlePacket)
        }
    }

    /// Returns false once this read operation has published terminal EOF. A
    /// seek from that state schedules its own operation on the serial queue.
    private func readNextPacket(httpStatus: DemuxHTTPStatus) -> Bool {
        let packet = Packet()
        guard let corePacket = packet.corePacket else {
            return true
        }
        httpStatus.code = 0
        let readResult = av_read_frame(formatCtx, corePacket)
        if readResult >= 0 {
            updateBytesRead(packetSize: Int64(max(0, corePacket.pointee.size)), force: false)
        } else {
            updateBytesRead(force: true)
        }
        let (readStillCurrent, packetEpoch): (Bool, UInt64) = condition.withLock {
            guard state == .reading || state == .paused else { return (false, timelineEpoch) }
            if options.formatName == "hls", let formatCtx {
                // A playlist reload can publish ENDLIST on the final read,
                // even when FFmpeg leaves the original duration unchanged.
                cachedSeekable = formatCtx.pointee.ctx_flags & AVFMTCTX_UNSEEKABLE == 0
            }
            return (true, timelineEpoch)
        }
        guard readStillCurrent else { return true }
        if readResult >= 0 {
            consecutiveReadErrors = 0
            // Live containers (HLS, DASH, IPTV) rewrite `metadata` while
            // reading. Refresh the snapshot here, on the demux thread that owns
            // formatCtx, every ~1 s of packets.
            metadataRefreshBudget -= 1
            if metadataRefreshBudget <= 0 {
                metadataRefreshBudget = 32
                refreshMetadataSnapshot()
            }
            writeRecordedPacket(corePacket)
            if corePacket.pointee.size <= 0 {
                return true
            }
            let first = assetTrackMap[corePacket.pointee.stream_index]
            if let first, first.isEnabled {
                packet.assetTrack = first
                packet.timelineEpoch = packetEpoch
                if options.formatName == "hls" {
                    if first.mediaType == .video || first.mediaType == .audio {
                        // An open EVENT/live playlist can append a tagged
                        // discontinuity without a seek; merge the newer schedule
                        // before this packet's offset is anchored.
                        refreshOpenHLSDiscontinuityScheduleIfNeeded(
                            for: packet, stream: corePacket.pointee.stream_index,
                            options: options, httpStatus: httpStatus
                        )
                        let priorOffset = hlsTimeline.currentOffset
                        let mapped = hlsTimeline.offset(for: packet, stream: corePacket.pointee.stream_index)
                        packet.presentationOffset = mapped.offset
                        packet.startsTimestampDiscontinuity = mapped.startsDiscontinuity
                        let readySubtitles = hlsTimeline.drainReadyPendingSubtitles(
                            offsetChanged: mapped.offset != priorOffset
                        )
                        dispatchHLSSubtitlePackets(readySubtitles)
                    } else if first.mediaType == .subtitle {
                        let readySubtitles = hlsTimeline.routeSubtitle(
                            packet: packet, stream: corePacket.pointee.stream_index
                        )
                        dispatchHLSSubtitlePackets(readySubtitles)
                        return true
                    }
                }
                if first.mediaType == .video {
                    if options.readVideoTime == 0 {
                        options.readVideoTime = CACurrentMediaTime()
                    }
                    videoTrack?.putPacket(packet: packet)
                } else if first.mediaType == .audio {
                    if options.readAudioTime == 0 {
                        options.readAudioTime = CACurrentMediaTime()
                    }
                    audioTrack?.putPacket(packet: packet)
                } else {
                    first.subtitle?.putPacket(packet: packet)
                }
            }
        } else {
            let io = formatCtx?.pointee.pb
            // FFmpeg can return EOF for AVIO EAGAIN. AVIO also sets eof_reached
            // on read errors, and avio_feof() may issue another blocking read.
            let readError = readResult == AVError.eof.code && io?.pointee.error == -Int32(EAGAIN)
                ? -Int32(EAGAIN) : readResult
            if retryTransientReadError(readError) {
                return true
            }
            let ioReachedEOF = io?.pointee.eof_reached == 1 && io?.pointee.error == 0
            if httpStatus.code == 0, readError == AVError.eof.code || ioReachedEOF {
                // Deliver any deferred HLS subtitles before EOF or seamless
                // loop restarts the timeline, so trailing cues are never lost.
                if options.formatName == "hls" {
                    dispatchHLSSubtitlePackets(hlsTimeline.drainAllPendingSubtitles())
                }
                let demuxTracks = demuxTracksSnapshot()
                // Only the queued (async) tracks can pre-buffer the next
                // cycle while the current one renders. A synchronous track
                // (e.g. an embedded subtitle track, or video/audio when
                // `syncDecodeVideo`/`syncDecodeAudio` is on) would decode the
                // next cycle's packets into the current cycle's render queue
                // and corrupt it, or stall waiting for render space. Those
                // fall back to the EOF + seek-to-start loop below.
                //
                // In-band closed-caption tracks are excluded from `isLoopModel`
                // here because they are fed by the video decoder while cycle 1
                // finishes draining; they flush and advance to cycle 2 in
                // `handleCodecDidFinished` once video has fully drained.
                if options.isLoopPlay,
                   videoAudioTracks.allSatisfy(\.supportsSeamlessLoop),
                   demuxTracks.allSatisfy({ !$0.isLoopModel })
                {
                    guard condition.withLock({ state == .reading || state == .paused }) else { return true }
                    demuxTracks.forEach { $0.isLoopModel = true }
                    if av_seek_frame(formatCtx, -1, startTime.value, AVSEEK_FLAG_BACKWARD) >= 0 {
                        condition.withLock { timelineEpoch &+= 1 }
                        // The rewind restarts at the playlist origin; keep the
                        // known discontinuity schedule for the next cycle.
                        hlsTimeline.restart(discontinuities: hlsDiscontinuities)
                    }
                } else {
                    condition.lock()
                    guard state == .reading || state == .paused else {
                        condition.unlock()
                        return true
                    }
                    // Publish EOF on demux-fed tracks before a synchronous
                    // decoder can block on a full render queue. In-band closed
                    // captions are fed asynchronously by the video decoder
                    // thread after demux EOF, so they must stay in .decoding.
                    state = .finished
                    demuxTracks.forEach { $0.signalEndOfFile() }
                    condition.unlock()
                    demuxTracks.forEach { $0.finishSynchronousDecoding() }
                    return false
                }
            } else {
                fail(.init(errorCode: .readFrame, avErrorCode: readError, httpStatus: httpStatus.code), duringRead: true)
            }
        }
        return true
    }

    /// Decides whether a non-EOF `av_read_frame` failure is worth retrying.
    /// Returns true when the caller should keep demuxing instead of failing.
    ///
    /// Live streams surface short network hiccups as EIO/ETIMEDOUT, and a
    /// non-blocking protocol read surfaces EAGAIN. Treating those as fatal ends
    /// playback on a blip that clears within a frame or two. Demux thread only.
    private func retryTransientReadError(_ readResult: Int32) -> Bool {
        let isNonBlocking = readResult == -Int32(EAGAIN) || readResult == -Int32(EINTR)
        condition.lock()
        defer { condition.unlock() }
        guard state == .reading || state == .paused else { return true }
        let io = formatCtx?.pointee.pb
        let ioIsSeekable = io.map { $0.pointee.seekable > 0 } ?? true
        let isLiveIOError = (options.isLiveStream || !ioIsSeekable)
            && (readResult == -Int32(EIO) || readResult == -Int32(ETIMEDOUT))
        let maxRetries: Int
        let backoff: TimeInterval
        if isNonBlocking {
            maxRetries = 10
            backoff = 0.010
        } else if isLiveIOError {
            maxRetries = 3
            backoff = 0.030
        } else {
            return false
        }
        guard consecutiveReadErrors < maxRetries else { return false }
        consecutiveReadErrors += 1
        if let io = formatCtx?.pointee.pb, io.pointee.error == readResult {
            io.pointee.error = 0
            io.pointee.eof_reached = 0
        }
        // Wait releases the condition lock. Seek and shutdown broadcast so
        // they can interrupt the backoff immediately.
        let retryAt = Date(timeIntervalSinceNow: backoff)
        while state == .reading || state == .paused {
            guard condition.wait(until: retryAt) else { break }
        }
        return true
    }

    private func pause() {
        condition.lock()
        if state == .reading {
            state = .paused
        }
        condition.unlock()
    }

    private func resume() {
        condition.lock()
        let becameReading = (state == .paused)
        if becameReading {
            state = .reading
            condition.signal()
        }
        condition.unlock()
        if becameReading {
            setTimerFireDate(.distantPast)
        }
    }
}

// MARK: MediaPlayback

extension MEPlayerItem: MediaPlayback {
    var seekable: Bool {
        condition.lock()
        defer { condition.unlock() }
        return cachedSeekable
    }

    public func prepareToPlay() {
        let operation = BlockOperation { [weak self] in
            guard let self else { return }
            Thread.current.name = (self.operationQueue.name ?? "") + "_open"
            Thread.current.stackSize = KSOptions.stackSize
            self.openThread()
        }
        operation.queuePriority = .veryHigh
        operation.qualityOfService = .userInteractive
        condition.lock()
        defer { condition.unlock() }
        guard state != .closed else { return }
        state = .opening
        openOperation = operation
        operationQueue.addOperation(operation)
    }

    public func shutdown() {
        condition.lock()
        guard state != .closed else {
            condition.unlock()
            return
        }
        state = .closed
        cachedSeekable = false
        let readOperation = self.readOperation
        let openOperation = self.openOperation
        let tracks = allPlayerItemTracks
        let assets = _assetTracks
        let registry = closedCaptionsRegistry
        let pendingSeek = seekingCompletionHandler
        seekingCompletionHandler = nil
        condition.broadcast()
        condition.unlock()
        var shutdownTracks = tracks
        var seenTracks = Set(shutdownTracks.map { ObjectIdentifier($0) })
        if let subtitle = registry.track?.subtitle, seenTracks.insert(ObjectIdentifier(subtitle)).inserted {
            shutdownTracks.append(subtitle)
        }
        for asset in assets {
            if let subtitle = asset.closedCaptionsTrack?.subtitle, seenTracks.insert(ObjectIdentifier(subtitle)).inserted {
                shutdownTracks.append(subtitle)
            }
        }
        if let pendingSeek {
            DispatchQueue.main.async {
                pendingSeek(false)
            }
        }
        invalidateCapacityTimer()
        // 故意循环引用。等结束了。才释放
        let closeOperation = BlockOperation {
            Thread.current.name = (self.operationQueue.name ?? "") + "_close"
            self.hlsTimeline.clearPendingSubtitles()
            self.tracksSnapshot().forEach { $0.shutdown() }
            KSLog("清空formatCtx")
            self.updateBytesRead()
            self.formatCtx?.pointee.interrupt_callback.opaque = nil
            self.formatCtx?.pointee.interrupt_callback.callback = nil
            // Drop every AVStream pointer *before* the context is freed: a
            // main-thread isEnabled read or a late select(track:) would
            // otherwise dereference freed memory.
            registry.reset()
            self.assetTracks.forEach { track in
                track.closedCaptionsRegistry = nil
                track.closedCaptionsTrack?.detachStream()
                track.closedCaptionsTrack?.subtitle?.shutdown()
                track.closedCaptionsTrack = nil
                track.detachStream()
            }
            self.closeInput()
            self.duration = 0
            self.closeOperation = nil
            self.operationQueue.cancelAllOperations()
        }
        closeOperation.queuePriority = .veryHigh
        closeOperation.qualityOfService = .userInteractive
        if let readOperation {
            readOperation.cancel()
            closeOperation.addDependency(readOperation)
        }
        if let openOperation {
            openOperation.cancel()
            closeOperation.addDependency(openOperation)
        }
        // Must be stored before enqueueing: the operation clears it when done,
        // and storing it afterwards would keep the self <-> closeOperation
        // cycle alive forever (leaking the whole item).
        self.closeOperation = closeOperation
        operationQueue.addOperation(closeOperation)
        // Immediately wake and tear down track buffers so decode threads release
        // 4K CVPixelBuffers right away instead of waiting for readOperation to exit.
        DispatchQueue.global(qos: .userInitiated).async {
            shutdownTracks.forEach { $0.shutdown() }
        }
    }

    func stopRecord() {
        recorderLock.withLock { closeOutputFormatContextLocked(writeTrailer: true) }
    }

    public func seek(time: TimeInterval, completion: @escaping ((Bool) -> Void)) {
        seek(time: time, discardPreroll: false, completion: completion)
    }

    func seek(time: TimeInterval, discardPreroll: Bool, completion: @escaping (Bool) -> Void) {
        guard time.isFinite else {
            completion(false)
            return
        }
        resetVideoDisplayFPS()
        var shouldFlushTracks = false
        var shouldStartRead = false
        var handled = true
        var replacedHandler: ((Bool) -> Void)?
        condition.lock()
        if state == .reading || state == .paused {
            seekTime = time
            state = .seeking
            seekingCompletionHandler = completion
            seekFlushPending = true
            condition.broadcast()
            shouldFlushTracks = true
        } else if state == .opened || state == .finished {
            // openThread schedules the read for .opened. Publish this seek
            // now so it is processed before the first packet read.
            shouldStartRead = state == .finished
            // A synchronous EOF drain can still be waiting for render space
            // on the serial demux queue needed by the replacement read.
            shouldFlushTracks = shouldStartRead && readOperation?.isExecuting == true
            seekTime = time
            state = .seeking
            seekingCompletionHandler = completion
        } else if state == .seeking {
            seekTime = time
            replacedHandler = seekingCompletionHandler
            seekingCompletionHandler = completion
        } else {
            // idle/opening/closed/failed: nothing will ever complete it.
            handled = false
        }
        if handled {
            discardSeekPreroll = discardPreroll
            seekRequestID &+= 1
            timelineEpoch &+= 1
            flags.withLock { $0.seekID = seekRequestID }
        }
        let seekEpoch = timelineEpoch
        let tracks = allPlayerItemTracks
        let assets = _assetTracks
        let registry = closedCaptionsRegistry
        condition.unlock()
        if let replacedHandler {
            // Superseded by a newer target: report it instead of dropping it.
            DispatchQueue.main.async {
                replacedHandler(false)
            }
        }
        guard handled else {
            completion(false)
            return
        }
        registry.setMinimumTimelineEpoch(seekEpoch)
        if shouldFlushTracks {
            // Unblock a producer waiting on a full queue. The accurate seek
            // target is applied after the demuxer confirms the seek.
            var allTracks = tracks
            var seen = Set(allTracks.map { ObjectIdentifier($0) })
            if let subtitle = registry.track?.subtitle, seen.insert(ObjectIdentifier(subtitle)).inserted {
                allTracks.append(subtitle)
            }
            for asset in assets {
                if let subtitle = asset.closedCaptionsTrack?.subtitle, seen.insert(ObjectIdentifier(subtitle)).inserted {
                    allTracks.append(subtitle)
                }
            }
            allTracks.forEach { $0.flushDecodedFrames(seekTarget: 0, onPresentationTimeline: false, timelineEpoch: seekEpoch) }
            condition.withLock {
                seekFlushPending = false
                condition.broadcast()
            }
        }
        if shouldStartRead {
            read()
        }
    }
}

extension MEPlayerItem: CodecCapacityDelegate {
    func codecDidChangeCapacity() {
        let sample = condition.withLock { (seekID: seekRequestID, isFirst: isFirst, isSeek: isSeek) }
        guard isCurrentSeekEpoch(sample.seekID), let capacitys = bufferingCapacities() else { return }
        var loadingState = options.playable(capacitys: capacitys, isFirst: sample.isFirst, isSeek: sample.isSeek)
        if sample.isFirst, loadingState.isPlayable, options.isLiveStream, condition.withLock({
            // Startup alignment must not retime a timeline positioned by a seek.
            guard seekRequestID == sample.seekID, !hasCompletedExplicitSeek,
                  state != .seeking, state != .closed else { return false }
            alignLiveTracksForStart()
            return true
        }) {
            // Trimming may have emptied a queue: only start when still playable.
            loadingState = options.playable(capacitys: capacitys, isFirst: sample.isFirst, isSeek: sample.isSeek)
        }
        guard isCurrentSeekEpoch(sample.seekID) else { return }
        delegate?.sourceDidChange(self, loadingState: loadingState)
        guard condition.withLock({
            guard seekRequestID == sample.seekID, state != .seeking, state != .closed else { return false }
            if loadingState.isPlayable {
                isFirst = false
                isSeek = false
            }
            return true
        }) else { return }
        if loadingState.isPlayable {
            if loadingState.loadedTime > options.maxBufferDuration {
                adaptableVideo(loadingState: loadingState)
                pause()
            } else if loadingState.loadedTime < options.maxBufferDuration / 2 {
                resume()
            }
        } else {
            resume()
            adaptableVideo(loadingState: loadingState)
        }
    }

    private func isCurrentSeekEpoch(_ seekID: UInt64) -> Bool {
        condition.withLock { seekRequestID == seekID && state != .seeking && state != .closed }
    }

    private var requiredDecoderError: NSError? {
        let hasVideo = videoAudioTracks.contains { $0.mediaType == .video }
        if hasVideo, let error = videoTrack?.decodeError { return error }
        return hasVideo ? nil : audioTrack?.decodeError
    }

    private func bufferingCapacities() -> [CapacityProtocol]? {
        if let error = requiredDecoderError {
            fail(error, duringRead: true)
            return nil
        }
        guard let videoTrack, let audioTrack else { return videoAudioTracks }
        if audioTrack.decodeError != nil {
            liveAudioSilentSince = nil
            isAudioIgnoredForBuffering = true
            setAudioStalled(true)
            return [videoTrack]
        }
        guard options.isLiveStream else {
            if isAudioIgnoredForBuffering {
                isAudioIgnoredForBuffering = false
                setAudioStalled(false)
            }
            return videoAudioTracks
        }
        let audioHasData = audioTrack.frameCount > 0 || audioTrack.packetCount > 0
        let videoHasData = videoTrack.frameCount > 0 || videoTrack.packetCount > 0
        var ignoreAudio = false
        if audioHasData {
            liveAudioSilentSince = nil
        } else if !audioTrack.isEndOfFile, videoHasData {
            let now = CACurrentMediaTime()
            let videoNearSaturation = videoTrack.frameCount >= 2 && (
                videoTrack.isPacketQueueApproachingCapacity ||
                    (options.maxBufferDuration.isFinite && options.maxBufferDuration > 0 && videoTrack.loadedTime >= options.maxBufferDuration)
            )
            if videoNearSaturation {
                ignoreAudio = true
                if liveAudioSilentSince == nil {
                    liveAudioSilentSince = now
                }
            } else if let since = liveAudioSilentSince {
                ignoreAudio = isAudioIgnoredForBuffering || now - since >= 3.0
            } else {
                liveAudioSilentSince = now
            }
        }
        if ignoreAudio != isAudioIgnoredForBuffering {
            isAudioIgnoredForBuffering = ignoreAudio
            KSLog("[audio] live audio \(ignoreAudio ? "failed/silent, buffering on video only" : "recovered")")
            if !ignoreAudio {
                setAudioStalled(false)
            }
        }
        if ignoreAudio {
            setAudioStalled(true)
            return videoAudioTracks.filter { $0.mediaType != .audio }
        }
        return videoAudioTracks
    }

    private func alignLiveTracksForStart() {
        guard let vTrack = videoTrack, let vFirst = vTrack.outputRenderQueue.peek() else {
            return
        }
        let vTime = vFirst.cmtime
        let vSec = vTime.seconds
        guard vSec.isFinite else { return }
        if let aTrack = audioTrack, let aFirst = aTrack.outputRenderQueue.peek() {
            let aSec = aFirst.seconds
            if aSec.isFinite {
                let delta = vSec - aSec
                if delta > 0.06, delta < 5.0 {
                    // Audio started before the first video IDR: drop stale audio
                    // frames up to the first video frame's timestamp.
                    let threshold = vSec - 0.03
                    while aTrack.outputRenderQueue.count > 1,
                          let nextA = aTrack.outputRenderQueue.peek(),
                          nextA.seconds < threshold
                    {
                        _ = aTrack.outputRenderQueue.pop(where: nil)
                    }
                    // Every decoded frame was stale: also drop the queued
                    // packets from before the first video frame, otherwise
                    // they are decoded next and audio still starts early.
                    if let lastA = aTrack.outputRenderQueue.peek(), lastA.seconds < threshold,
                       let asyncAudio = aTrack as? AsyncPlayerItemTrack<AudioFrame>
                    {
                        while asyncAudio.packetQueue.pop(where: { item, _ in item.seconds < threshold }) != nil {}
                    }
                } else if delta < -0.06, delta > -5.0 {
                    // Video started ahead of audio: drop stale video frames up to
                    // the first audio frame's timestamp.
                    while vTrack.outputRenderQueue.count > 1,
                          let nextV = vTrack.outputRenderQueue.peek(),
                          nextV.seconds < aSec - 0.03
                    {
                        _ = vTrack.outputRenderQueue.pop(where: nil)
                    }
                }
            }
        }
        if let alignedV = vTrack.outputRenderQueue.peek() {
            let alignedA = audioTrack?.outputRenderQueue.peek()?.presentationTime ?? alignedV.presentationTime
            updateClocks(videoTime: alignedV.presentationTime, audioTime: alignedA)
        }
    }

    func codecDidFinished(track: some CapacityProtocol) {
        // Called from render threads (including the CoreAudio RT thread):
        // never run the bookkeeping, delegate calls or seek there. Coalesce to
        // one pending main-thread pass.
        let isAudio = track.mediaType == .audio
        let seekID = flags.withLock { flags -> UInt64? in
            guard !flags.seeking else { return nil }
            if isAudio { setAudioStalled(true) }
            guard flags.codecFinishPending != flags.seekID else { return nil }
            flags.codecFinishPending = flags.seekID
            return flags.seekID
        }
        guard let seekID else { return }
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            self.flags.withLock {
                if $0.codecFinishPending == seekID { $0.codecFinishPending = nil }
            }
            self.handleCodecDidFinished(seekID: seekID)
        }
    }

    @MainActor
    private func handleCodecDidFinished(seekID: UInt64) {
        guard isCurrentSeekEpoch(seekID), videoAudioTracks.allSatisfy(\.isDrained),
              delegate?.hasPendingVideoFrame(for: self) != true,
              isCurrentSeekEpoch(seekID) else { return }
        if let error = requiredDecoderError {
            fail(error, duringRead: true)
            return
        }
        delegate?.sourceDidFinished(self)
        guard isCurrentSeekEpoch(seekID) else { return }
        guard options.isLoopPlay else {
            setTimerFireDate(.distantFuture)
            return
        }

        setAudioStalled(audioTrack == nil)
        clocks.withLock { $0.videoPlayback.reset() }
        let (sourceState, nextEpoch, registry) = condition.withLock { (state, timelineEpoch, closedCaptionsRegistry) }
        switch sourceState {
        case .finished:
            demuxTracksSnapshot().forEach { $0.isLoopModel = false }
            setTimerFireDate(.distantFuture)
            seek(time: 0) { _ in }
        case .reading, .paused:
            // Video has fully drained cycle 1. Flush in-band closed captions
            // and advance their epoch before videoTrack begins decoding cycle 2
            // so cycle-1 captions never bleed into cycle 2.
            registry.setMinimumTimelineEpoch(nextEpoch)
            closedCaptionTracksSnapshot().forEach {
                $0.flushDecodedFrames(seekTarget: 0, onPresentationTimeline: false, timelineEpoch: nextEpoch)
            }
            demuxTracksSnapshot().forEach { $0.isLoopModel = false }
            resume()
            setTimerFireDate(.distantPast)
        default:
            demuxTracksSnapshot().forEach { $0.isLoopModel = false }
        }
    }

    private func adaptableVideo(loadingState: LoadingState) {
        condition.lock()
        let isSeeking = (state == .seeking)
        condition.unlock()
        if options.videoDisable || videoAdaptation == nil || loadingState.isEndOfFile || loadingState.isSeek || isSeeking {
            return
        }
        guard let track = videoTrack else {
            return
        }
        videoAdaptation?.loadedCount = track.packetCount + track.frameCount
        videoAdaptation?.currentPlaybackTime = currentPlaybackTime
        videoAdaptation?.isPlayable = loadingState.isPlayable
        guard let (oldBitRate, newBitrate) = options.adaptable(state: videoAdaptation), oldBitRate != newBitrate,
              let newFFmpegAssetTrack = assetTracks.first(where: { $0.mediaType == .video && !$0.isAttachedPicture && $0.bitRate == newBitrate })
        else {
            return
        }
        configureVideoTrack(newFFmpegAssetTrack)
        assetTracks.first { $0.mediaType == .video && $0.isEnabled }?.isEnabled = false
        newFFmpegAssetTrack.isEnabled = true
        findBestAudio(videoTrack: newFFmpegAssetTrack)
        let bitRateState = VideoAdaptationState.BitRateState(bitRate: newBitrate, time: CACurrentMediaTime())
        videoAdaptation?.bitRateStates.append(bitRateState)
        delegate?.sourceDidChange(oldBitRate: oldBitRate, newBitrate: newBitrate)
    }

    private func configureVideoTrack(_ track: FFmpegAssetTrack) {
        let rotation = track.rotation
        if rotation > 0, options.autoRotate, !track.didConfigureAutoRotate {
            track.didConfigureAutoRotate = true
            // Rotation is a property of this stream, not of the shared
            // options: a retry or the next playlist item must not
            // inherit `transpose=clock` and stay software-decoded.
            track.forceSoftwareDecode = true
            if abs(rotation - 90) <= 1 {
                track.additionalVideoFilters.append("transpose=clock")
            } else if abs(rotation - 180) <= 1 {
                track.additionalVideoFilters.append("hflip")
                track.additionalVideoFilters.append("vflip")
            } else if abs(rotation - 270) <= 1 {
                track.additionalVideoFilters.append("transpose=cclock")
            } else if abs(rotation) > 1 {
                track.additionalVideoFilters.append("rotate=\(rotation)*PI/180")
            }
        }
        options.process(assetTrack: track)
    }

    private func findBestAudio(videoTrack: FFmpegAssetTrack) {
        guard videoAdaptation != nil, let first = assetTracks.first(where: { $0.mediaType == .audio && $0.isEnabled }) else {
            return
        }
        // `bestAudioForVideo` is precomputed on the open thread. Calling
        // av_find_best_stream here would walk formatCtx from the main thread
        // while the close thread can free it.
        guard let index = condition.withLock({
            hasManualAudioSelection ? nil : bestAudioForVideo[videoTrack.trackID]
        }) else {
            return
        }
        if index != first.trackID {
            first.isEnabled = false
            assetTracks.first { $0.mediaType == .audio && $0.trackID == index }?.isEnabled = true
        }
    }
}

extension MEPlayerItem: OutputRenderSourceDelegate {
    func mainClock() -> KSClock {
        clocks.withLock { $0.audioStalled ? $0.video : $0.audio }
    }

    public func setVideo(time: CMTime, position: Int64) {
        let lastMediaTime = clocks.withLock {
            $0.video.time = time
            $0.video.position = position
            $0.videoPlayback.noteFrame(time.seconds, at: $0.video.lastMediaTime)
            return $0.video.lastMediaTime
        }
        let diff = lastMediaTime - lastVideoDisplayTime
        videoDisplayCount += 1
        if diff > 1 {
            dynamicInfo.displayFPS = Double(videoDisplayCount) / diff
            videoDisplayCount = 0
            lastVideoDisplayTime = lastMediaTime
        }
    }

    /// resetVideoDisplayFPS restarts the measured display-FPS window, so a
    /// resume after a pause or a seek never divides a stale display count by
    /// the paused/seeked wall-clock delta (which used to report 0 or an absurd
    /// FPS for the following second).
    func resetVideoDisplayFPS() {
        runOnMainThread { [weak self] in
            guard let self else { return }
            self.videoDisplayCount = 0
            self.lastVideoDisplayTime = CACurrentMediaTime()
        }
    }

    public func setAudio(time: CMTime, position: Int64) {
        clocks.withLock {
            $0.audio.time = time
            $0.audio.position = position
        }
    }

    var nextVideoPreviewFrame: VideoVTBFrame? {
        guard let videoTrack else { return nil }
        return videoTrack.outputRenderQueue.peek() ?? videoTrack.eofVideoPreviewFrame
    }

    func discardVideoPreviewFrame(_ frame: VideoVTBFrame) {
        videoTrack?.discardVideoPreviewFrame(frame)
    }

    var hasExhaustedVideoFrames: Bool { videoTrack?.isDrained ?? true }

    public func getVideoOutputRender(force: Bool) -> VideoVTBFrame? {
        guard let videoTrack else {
            return nil
        }
        if force {
            return videoTrack.getOutputRender()
        }
        let (audioStalled, audioClock) = clocks.withLock { ($0.audioStalled, $0.audio) }
        if audioStalled {
            return pacedVideoFrame(from: videoTrack)
        }
        var type = ClockProcessType.remain
        let frame = videoTrack.getOutputRender { frame, count in
            (dynamicInfo.audioVideoSyncDiff, type) = options.videoClockSync(main: audioClock, nextVideoTime: frame.presentationTime.seconds, fps: Double(frame.fps), frameCount: count)
            return type != .remain
        }
        switch type {
        case .remain, .next:
            break
        case .dropNextFrame:
            if videoTrack.getOutputRender() != nil {
                dynamicInfo.droppedVideoFrameCount += 1
            }
        case .flush:
            let count = videoTrack.outputRenderQueue.count
            videoTrack.outputRenderQueue.flush()
            dynamicInfo.droppedVideoFrameCount += UInt32(count)
        case .seek:
            videoTrack.outputRenderQueue.flush()
            videoTrack.seekTime = (audioClock.time - (frame?.presentationOffset ?? .zero)).seconds
        case .dropNextPacket:
            if let videoTrack = videoTrack as? AsyncPlayerItemTrack {
                let packet = videoTrack.packetQueue.pop { item, _ -> Bool in
                    !item.isKeyFrame
                }
                if packet != nil {
                    dynamicInfo.droppedVideoPacketCount += 1
                }
            }
        case .dropGOPPacket:
            if let videoTrack = videoTrack as? AsyncPlayerItemTrack {
                var packet: Packet? = nil
                repeat {
                    packet = videoTrack.packetQueue.pop { item, _ -> Bool in
                        !item.isKeyFrame
                    }
                    if packet != nil {
                        dynamicInfo.droppedVideoPacketCount += 1
                    }
                } while packet != nil
            }
        }
        return frame
    }

    func pacedVideoFrame(from track: SyncPlayerItemTrack<VideoVTBFrame>) -> VideoVTBFrame? {
        dynamicInfo.audioVideoSyncDiff = 0
        let now = CACurrentMediaTime()
        let headTime = track.outputRenderQueue.peek()?.presentationTime.seconds
        let mediaTime = clocks.withLock { clocks -> TimeInterval? in
            guard let mediaTime = clocks.videoPlayback.time(at: now) else { return nil }
            if let headTime, headTime.isFinite, abs(headTime - mediaTime) > videoClockDiscontinuityThreshold {
                clocks.videoPlayback.reset(to: headTime, at: now)
                return headTime
            }
            return mediaTime
        }
        guard let mediaTime else {
            // The first displayed frame anchors the video-only timeline.
            return track.getOutputRender()
        }
        var result: VideoVTBFrame?
        // At high rates several frames can become due between display ticks.
        // Keep the newest one, bounded by the frames queued at the start.
        for _ in 0 ..< max(1, track.frameCount) {
            guard let frame = track.getOutputRender(where: { frame, _ in
                let time = frame.presentationTime.seconds
                // A backward jump encountered within this batch stays queued
                // so it can re-anchor the clock at the next render tick.
                return !time.isFinite || (time <= mediaTime && mediaTime - time <= videoClockDiscontinuityThreshold)
            }) else { break }
            if result != nil {
                dynamicInfo.droppedVideoFrameCount += 1
            }
            result = frame
        }
        return result
    }

    public func getAudioOutputRender() -> AudioFrame? {
        audioTrack?.getOutputRender()
    }
}

/// FFmpeg's HLS demuxer can reuse the same PTS range in successive
/// segments, and a discontinuity segment can also restart ahead of the
/// previous one (7 s -> 20 s). Assign the offset before the audio and video
/// decode paths diverge, so both consume the same presentation timeline
/// regardless of decode speed and jump direction.
///
/// The known `#EXT-X-DISCONTINUITY` schedule anchors every boundary. A
/// tagged boundary decides what counts as a new epoch even when the raw
/// timestamp step is small (a short forward jump), and the playlist origin
/// known at open anchors a seek whose first packet is not that origin.
struct HLSPresentationTimeline {
    private struct Stream {
        let dts: CMTime
        let offset: CMTime
        /// Duration of this stream's previous packet, used to tell a normal
        /// inter-packet step from a forward discontinuity jump.
        let duration: TimeInterval
    }

    /// The smallest inter-packet step that can start a forward epoch when the
    /// packet also crosses a tagged boundary.
    private static let minimumEpochStep: TimeInterval = 0.1
    /// A step this much larger than the predecessor's duration starts a new
    /// epoch even without a tagged boundary (an unknown schedule).
    private static let forwardJumpTolerance: TimeInterval = 1
    /// A packet this close before the tagged position still counts as
    /// crossing it, absorbing a frame of rounding in the EXTINF sum.
    private static let boundaryTolerance: TimeInterval = 0.02
    /// Subtitle backward jump below `latestMediaPresentation` that signals a
    /// post-discontinuity cue arriving before audio/video anchored the new
    /// segment (when no `#EXT-X-DISCONTINUITY` schedule is known).
    private static let subtitleBackwardResetThreshold: TimeInterval = 0.5
    /// Tighter backward threshold when an upcoming `#EXT-X-DISCONTINUITY` tag
    /// is already known in the playlist schedule.
    private static let subtitleScheduledBackwardThreshold: TimeInterval = 0.25
    /// Small backward mux-jitter tolerance near a scheduled boundary so a late
    /// outgoing cue (e.g. 0.96 s arriving when A/V is at 0.98 s) is not treated
    /// as a backward reset into the incoming segment.
    private static let subtitleBackwardJitterTolerance: TimeInterval = 0.05
    /// Large forward jump ahead of `latestMediaPresentation` when no scheduled
    /// discontinuity is loaded yet (e.g. live/EVENT playlist before reload).
    private static let subtitleUnscheduledForwardJumpThreshold: TimeInterval = 10
    /// How much monotonic media progress without an offset change expires a
    /// deferred subtitle and flushes it on the current epoch.
    private static let subtitleDeferWindow: TimeInterval = 1
    /// Upper bound on holding a subtitle while waiting for a scheduled boundary.
    private static let subtitleScheduledDeferMaxWait: TimeInterval = 15
    /// Maximum lead after a freshly anchored boundary that a backward-arrived
    /// deferred subtitle is still treated as belonging to the incoming segment
    /// rather than a trailing cue from the outgoing segment.
    private static let subtitleIncomingSegmentLeadTolerance: TimeInterval = 2
    private static let maxPendingSubtitles = 128

    private struct PendingSubtitle {
        let packet: Packet
        let streamIndex: Int32
        let timestamp: CMTime?
        let deferredAtMediaSeconds: TimeInterval
        let wasBackwardAtArrival: Bool
    }

    private var streams: [Int32: Stream] = [:]
    private var initialDTS: [Int32: CMTime] = [:]
    /// The transition computed for each tagged boundary. The first stream to
    /// reach it anchors the segment at its playlist position; a sibling that
    /// reaches the same boundary reuses that exact offset, so the streams
    /// keep their interleave instead of landing on different timelines.
    private var anchorOffsets: [Int: CMTime] = [:]
    private var offset = CMTime.zero
    private var previousEpochOffset: CMTime?
    private var latestMediaPresentation: CMTime?
    private var subtitleOffsets: [Int32: CMTime] = [:]
    private var lastSubtitleRawTimestamp: [Int32: CMTime] = [:]
    private var pendingSubtitles = HeadIndexDeque<PendingSubtitle>()
    private var end: CMTime?
    /// Playlist-relative positions of the `#EXT-X-DISCONTINUITY` tags
    /// (`#EXTINF` sum), in playback order.
    private var discontinuities: [CMTime] = []
    /// Per-stream cursor into `discontinuities`. A shared cursor let the
    /// first stream to reach a jump consume the tag, so the sibling fell
    /// back to the packet-gap heuristic and landed on a different timeline.
    private var nextDiscontinuity: [Int32: Int] = [:]
    /// The last boundary a stream crossed. A sibling arriving at the same
    /// tagged boundary applies the same playlist transition even when its
    /// own step is just under the forward-gap threshold.
    private var lastCrossedBoundary: Int?
    /// Container start (`formatCtx->start_time`): the playlist origin every
    /// stream starts at. It survives a seek so the first packet after the
    /// seek - which is not the origin - cannot skew the anchoring.
    private let playlistOrigin: CMTime?
    /// Set after a seek: seed each stream's origin from `playlistOrigin`
    /// instead of its first packet.
    private var preferPlaylistOrigin = false

    var currentOffset: CMTime { offset }
    var pendingSubtitleCount: Int { pendingSubtitles.count }

    init(discontinuities: [CMTime] = [], playlistOrigin: CMTime? = nil) {
        self.discontinuities = discontinuities
        self.playlistOrigin = playlistOrigin
    }

    /// Forgets the packets of the previous epoch but keeps the known
    /// schedule. `preferPlaylistOrigin` is for seeks that land inside a
    /// segment; a rewind to the playlist start learns the origin from its
    /// first packet as usual.
    mutating func restart(discontinuities: [CMTime], preferPlaylistOrigin: Bool = false) {
        streams.removeAll()
        initialDTS.removeAll()
        anchorOffsets.removeAll()
        offset = .zero
        previousEpochOffset = nil
        latestMediaPresentation = nil
        subtitleOffsets.removeAll()
        lastSubtitleRawTimestamp.removeAll()
        pendingSubtitles.removeAll()
        end = nil
        self.discontinuities = discontinuities
        nextDiscontinuity.removeAll()
        lastCrossedBoundary = nil
        self.preferPlaylistOrigin = preferPlaylistOrigin
    }

    mutating func clearPendingSubtitles() {
        pendingSubtitles.removeAll()
    }

    /// Replaces the schedule with a reloaded snapshot without dropping the
    /// packet history. A live/EVENT reload only ever appends segments after
    /// the ones playback already used, so the per-stream cursors stay valid.
    mutating func updateDiscontinuities(_ discontinuities: [CMTime]) {
        self.discontinuities = discontinuities
        for (stream, cursor) in nextDiscontinuity where cursor > discontinuities.count {
            nextDiscontinuity[stream] = discontinuities.count
        }
        anchorOffsets = anchorOffsets.filter { $0.key < discontinuities.count }
        if let crossed = lastCrossedBoundary, crossed >= discontinuities.count {
            lastCrossedBoundary = nil
        }
    }

    /// The offset a packet is presented with, plus whether this packet is the
    /// first of a new discontinuity epoch. The track drains delayed frames
    /// from the old epoch before decoding it, so they keep the old offset.
    struct PacketOffset {
        let offset: CMTime
        let startsDiscontinuity: Bool
    }

    mutating func offset(for packet: Packet, stream index: Int32) -> PacketOffset {
        guard let raw = packet.corePacket?.pointee else { return PacketOffset(offset: offset, startsDiscontinuity: false) }
        let decodeTimestamp = raw.dts == Int64.min ? (packet.assetTrack.mediaType == .audio ? raw.pts : Int64.min) : raw.dts
        guard decodeTimestamp != Int64.min else { return PacketOffset(offset: streams[index]?.offset ?? offset, startsDiscontinuity: false) }
        let dts = packet.timebase.cmtime(for: decodeTimestamp)
        guard dts.isNumeric else { return PacketOffset(offset: streams[index]?.offset ?? offset, startsDiscontinuity: false) }
        let packetDuration = packet.timebase.cmtime(for: max(0, packet.duration))
        return apply(dts: dts, duration: packetDuration, pts: packet.cmtime, stream: index)
    }

    /// Timestamp-only form of `offset(for:stream:)`, so the boundary rules can
    /// be exercised deterministically without building an FFmpeg packet.
    mutating func apply(dts: CMTime, duration: CMTime, pts: CMTime?, stream index: Int32) -> PacketOffset {
        let previous = streams[index]
        if previous == nil {
            initialDTS[index] = preferPlaylistOrigin ? (playlistOrigin ?? dts) : dts
        }
        let priorOffset = offset
        let cursor = nextDiscontinuity[index] ?? 0
        let streamOffset: CMTime
        let startsDiscontinuity: Bool
        if let previous, dts < previous.dts {
            // A backward reset anchors the new segment at its playlist
            // position. Each stream keeps its own cursor, so a sibling that
            // reported this boundary first cannot make this one miss it.
            if let anchored = discontinuityOffset(dts: dts, index: index, cursor: cursor) {
                offset = anchored
                nextDiscontinuity[index] = cursor + 1
                lastCrossedBoundary = cursor
            } else if previous.offset == offset, let end {
                offset = end - dts
            }
            streamOffset = offset
            startsDiscontinuity = true
        } else if let previous, isForwardDiscontinuityJump(dts, previous: previous, index: index, cursor: cursor) {
            // A forward jump (7 s -> 20 s) is the same boundary in the other
            // direction: anchor the segment to its playlist position.
            if let anchored = discontinuityOffset(dts: dts, index: index, cursor: cursor) {
                offset = anchored
                nextDiscontinuity[index] = cursor + 1
                lastCrossedBoundary = cursor
            }
            streamOffset = offset
            startsDiscontinuity = true
        } else {
            streamOffset = previous?.offset ?? offset
            startsDiscontinuity = false
        }
        if offset != priorOffset {
            previousEpochOffset = priorOffset
        }
        let durationSeconds = duration.isNumeric ? duration.seconds : 0
        streams[index] = Stream(dts: dts, offset: streamOffset, duration: durationSeconds)
        if streamOffset == offset {
            let reference = (pts?.isNumeric == true ? pts! : dts) + streamOffset
            if reference.isNumeric {
                latestMediaPresentation = reference
            }
        }
        if let pts, pts.isNumeric {
            let packetEnd = pts + duration + streamOffset
            if packetEnd.isNumeric, end.map({ packetEnd > $0 }) ?? true { end = packetEnd }
        }
        return PacketOffset(offset: streamOffset, startsDiscontinuity: startsDiscontinuity)
    }

    /// Extracts the raw presentation timestamp of a subtitle packet.
    private func rawSubtitleTimestamp(for packet: Packet) -> CMTime? {
        if packet.cmtime.isNumeric {
            return packet.cmtime
        } else if let raw = packet.corePacket?.pointee, raw.dts != Int64.min {
            let dts = packet.timebase.cmtime(for: raw.dts)
            return dts.isNumeric ? dts : nil
        }
        return nil
    }

    /// Maps a subtitle packet onto the active HLS media epoch without letting
    /// sparse subtitle gaps disturb audio/video boundary anchoring or `end`.
    mutating func subtitleOffset(for packet: Packet, stream index: Int32) -> PacketOffset {
        applySubtitle(timestamp: rawSubtitleTimestamp(for: packet), stream: index)
    }

    /// Routes an HLS subtitle packet: if its timestamp appears to cross a
    /// discontinuity before the first audio/video packet of the new segment
    /// has anchored the new offset, defers it briefly until audio/video anchors
    /// (or expires on monotonic media progress / EOF). Returns any packets
    /// ready to dispatch now, in FIFO order.
    mutating func routeSubtitle(packet: Packet, stream index: Int32) -> [(Packet, PacketOffset)] {
        let rawTime = rawSubtitleTimestamp(for: packet)
        guard let deferred = shouldDeferSubtitle(timestamp: rawTime, stream: index) else {
            let mapped = applySubtitle(timestamp: rawTime, stream: index)
            return [(packet, mapped)]
        }
        var flushed: [(Packet, PacketOffset)] = []
        if pendingSubtitles.count >= Self.maxPendingSubtitles,
           let oldest = pendingSubtitles.popFirst()
        {
            let mapped = applySubtitle(timestamp: oldest.timestamp, stream: oldest.streamIndex)
            flushed.append((oldest.packet, mapped))
        }
        pendingSubtitles.append(PendingSubtitle(
            packet: packet,
            streamIndex: index,
            timestamp: rawTime,
            deferredAtMediaSeconds: deferred.mediaSeconds,
            wasBackwardAtArrival: deferred.wasBackward
        ))
        return flushed
    }

    /// Releases deferred HLS subtitle packets once an audio/video packet has
    /// anchored a new offset (`offsetChanged == true`) or monotonic media
    /// progress confirms no discontinuity occurred.
    mutating func drainReadyPendingSubtitles(offsetChanged: Bool) -> [(Packet, PacketOffset)] {
        guard !pendingSubtitles.isEmpty else { return [] }
        if offsetChanged {
            let buffered = pendingSubtitles.drainAll()
            return buffered.map { entry in
                let allowPreviousEpochFallback: Bool
                if entry.wasBackwardAtArrival,
                   let timestamp = entry.timestamp, timestamp.isNumeric,
                   let mediaTime = latestMediaPresentation, mediaTime.isNumeric
                {
                    let newLead = (timestamp + offset).seconds - mediaTime.seconds
                    allowPreviousEpochFallback = newLead > Self.subtitleIncomingSegmentLeadTolerance
                } else {
                    allowPreviousEpochFallback = true
                }
                let mapped = applySubtitle(
                    timestamp: entry.timestamp,
                    stream: entry.streamIndex,
                    allowPreviousEpochFallback: allowPreviousEpochFallback
                )
                return (entry.packet, mapped)
            }
        }
        guard let mediaTime = latestMediaPresentation, mediaTime.isNumeric else { return [] }
        let mediaSeconds = mediaTime.seconds
        guard mediaSeconds.isFinite else { return [] }
        let nextBoundary = nextScheduledBoundaryPresentation()
        var ready: [(Packet, PacketOffset)] = []
        var remaining = HeadIndexDeque<PendingSubtitle>()
        var blockedStreams = Set<Int32>()
        pendingSubtitles.forEachElement { entry in
            if blockedStreams.contains(entry.streamIndex) {
                remaining.append(entry)
                return
            }
            let elapsed = mediaSeconds - entry.deferredAtMediaSeconds
            let waitingForScheduledBoundary: Bool
            if let nextBoundary {
                waitingForScheduledBoundary = mediaSeconds < nextBoundary + Self.subtitleDeferWindow
                    && elapsed < Self.subtitleScheduledDeferMaxWait
            } else {
                waitingForScheduledBoundary = false
            }
            let expired = !waitingForScheduledBoundary && elapsed >= Self.subtitleDeferWindow
            if expired {
                let mapped = applySubtitle(timestamp: entry.timestamp, stream: entry.streamIndex)
                ready.append((entry.packet, mapped))
            } else {
                blockedStreams.insert(entry.streamIndex)
                remaining.append(entry)
            }
        }
        pendingSubtitles = remaining
        return ready
    }

    /// Flushes every remaining deferred subtitle packet with the current offset
    /// (called before EOF or seamless-loop rewind so final cues are never lost).
    mutating func drainAllPendingSubtitles() -> [(Packet, PacketOffset)] {
        guard !pendingSubtitles.isEmpty else { return [] }
        let buffered = pendingSubtitles.drainAll()
        return buffered.map { entry in
            let mapped = applySubtitle(timestamp: entry.timestamp, stream: entry.streamIndex)
            return (entry.packet, mapped)
        }
    }

    private func nextScheduledBoundaryPresentation() -> TimeInterval? {
        var earliest: TimeInterval?
        for (stream, origin) in initialDTS where origin.isNumeric {
            let cursor = nextDiscontinuity[stream] ?? 0
            guard discontinuities.indices.contains(cursor) else { continue }
            let boundary = (origin + discontinuities[cursor]).seconds
            guard boundary.isFinite else { continue }
            earliest = earliest.map { min($0, boundary) } ?? boundary
        }
        return earliest
    }

    private func shouldDeferSubtitle(timestamp: CMTime?, stream index: Int32) -> (mediaSeconds: TimeInterval, wasBackward: Bool)? {
        guard let mediaTime = latestMediaPresentation, mediaTime.isNumeric else { return nil }
        let mediaSeconds = mediaTime.seconds
        guard mediaSeconds.isFinite else { return nil }
        let mappedSeconds: TimeInterval? = {
            guard let timestamp, timestamp.isNumeric else { return nil }
            let seconds = (timestamp + offset).seconds
            return seconds.isFinite ? seconds : nil
        }()
        let wasBackward = mappedSeconds.map { mediaSeconds - $0 > Self.subtitleBackwardJitterTolerance } ?? false
        // Preserve per-stream FIFO order while an earlier packet from the same
        // subtitle stream is already waiting for the next segment's anchor.
        if pendingSubtitles.contains(where: { $0.streamIndex == index }) {
            return (mediaSeconds, wasBackward)
        }
        guard let timestamp, let mappedSeconds else { return nil }
        // When one media stream already crossed the boundary and anchored the
        // new offset while a sibling is still draining the outgoing segment,
        // both offsets are known and `applySubtitle` can resolve immediately.
        let inSplitEpochTransition = previousEpochOffset != nil
            && previousEpochOffset != offset
            && streams.values.contains(where: { $0.offset == previousEpochOffset })
        if inSplitEpochTransition {
            return nil
        }
        let nextBoundary = nextScheduledBoundaryPresentation()
        let backwardDelta = mediaSeconds - mappedSeconds
        if let nextBoundary, mediaSeconds >= nextBoundary - Self.subtitleDeferWindow {
            // Near a scheduled `#EXT-X-DISCONTINUITY`, a backward step beyond
            // small mux jitter (even on a short segment with no prior subtitle
            // cue) or crossing the boundary must wait for A/V to anchor the new
            // epoch.
            if backwardDelta > Self.subtitleBackwardJitterTolerance || mappedSeconds >= nextBoundary - Self.boundaryTolerance {
                return (mediaSeconds, wasBackward)
            }
        }
        let backwardThreshold = nextBoundary != nil
            ? Self.subtitleScheduledBackwardThreshold
            : Self.subtitleBackwardResetThreshold
        if backwardDelta > backwardThreshold {
            return (mediaSeconds, wasBackward)
        }
        if let lastRaw = lastSubtitleRawTimestamp[index], lastRaw.isNumeric,
           timestamp < lastRaw, backwardDelta > Self.subtitleBackwardJitterTolerance
        {
            return (mediaSeconds, wasBackward)
        }
        let forwardDelta = mappedSeconds - mediaSeconds
        if let nextBoundary,
           mappedSeconds >= nextBoundary - Self.boundaryTolerance,
           forwardDelta > Self.forwardJumpTolerance
        {
            return (mediaSeconds, wasBackward)
        }
        if forwardDelta > Self.subtitleUnscheduledForwardJumpThreshold {
            return (mediaSeconds, wasBackward)
        }
        return nil
    }

    /// Timestamp-only form of `subtitleOffset(for:stream:)` for deterministic tests.
    mutating func applySubtitle(
        timestamp: CMTime?,
        stream index: Int32,
        allowPreviousEpochFallback: Bool = false
    ) -> PacketOffset {
        let previous = subtitleOffsets[index]
        var chosen = offset
        // While a sibling audio/video stream is still draining the outgoing
        // segment (or when flushing a subtitle that was deferred right before
        // the boundary crossed), a trailing subtitle packet from the outgoing
        // segment stays on `previousEpochOffset` if that aligns closer to the
        // active media clock.
        if let previousEpochOffset,
           previousEpochOffset != offset,
           previous == nil || previous == previousEpochOffset,
           allowPreviousEpochFallback || streams.values.contains(where: { $0.offset == previousEpochOffset }),
           let timestamp, timestamp.isNumeric,
           let mediaTime = latestMediaPresentation, mediaTime.isNumeric
        {
            let newDelta = abs((timestamp + offset).seconds - mediaTime.seconds)
            let oldDelta = abs((timestamp + previousEpochOffset).seconds - mediaTime.seconds)
            if oldDelta < newDelta {
                chosen = previousEpochOffset
            }
        }
        let startsDiscontinuity = previous.map { $0 != chosen } ?? false
        subtitleOffsets[index] = chosen
        if let timestamp, timestamp.isNumeric {
            lastSubtitleRawTimestamp[index] = timestamp
        }
        return PacketOffset(offset: chosen, startsDiscontinuity: startsDiscontinuity)
    }

    /// Whether an open (EVENT/live) playlist should be refetched before this
    /// packet is mapped: the packet moved past the end of the last snapshot,
    /// jumped forward, or reset backwards. Continuous packets inside the known
    /// schedule return false, so normal playback never fetches the playlist.
    func needsScheduleRefresh(dts: CMTime, stream index: Int32, scheduleEnd: TimeInterval) -> Bool {
        guard let previous = streams[index] else { return false }
        let seconds = dts.seconds
        guard seconds.isFinite, previous.dts.seconds.isFinite else { return false }
        if dts < previous.dts { return true }
        let gap = seconds - previous.dts.seconds
        if gap > max(Self.forwardJumpTolerance, previous.duration * 2) { return true }
        guard let origin = initialDTS[index], origin.isNumeric else { return false }
        return seconds - origin.seconds >= scheduleEnd - Self.boundaryTolerance
    }

    func needsScheduleRefresh(for packet: Packet, stream index: Int32, scheduleEnd: TimeInterval) -> Bool {
        guard let raw = packet.corePacket?.pointee else { return false }
        let decodeTimestamp = raw.dts == Int64.min ? (packet.assetTrack.mediaType == .audio ? raw.pts : Int64.min) : raw.dts
        guard decodeTimestamp != Int64.min else { return false }
        let dts = packet.timebase.cmtime(for: decodeTimestamp)
        guard dts.isNumeric else { return false }
        return needsScheduleRefresh(dts: dts, stream: index, scheduleEnd: scheduleEnd)
    }

    /// Elapsed presentation duration of the outgoing segment before a newly
    /// observed discontinuity on `stream` (including any prior epoch offset so
    /// successive discontinuities stay on the continuous presentation timeline).
    /// When `packet` already starts the incoming segment (a backward reset or
    /// forward jump past `minimumEpochStep`), uses the predecessor packet's end
    /// time; when `packet` is still continuous with the outgoing segment (e.g.
    /// FFmpeg parsed a reloaded playlist while draining the segment's tail),
    /// uses `packet`'s end time so the boundary aligns at the exact segment edge.
    func elapsedBeforeDiscontinuity(for packet: Packet, stream index: Int32) -> TimeInterval? {
        guard let previous = streams[index],
              let origin = initialDTS[index], origin.isNumeric,
              previous.dts.seconds.isFinite else {
            return streams.keys.compactMap { elapsedEndSecondsBefore(stream: $0) }.max()
        }
        let prevDuration = (previous.duration.isFinite && previous.duration > 0) ? previous.duration : 0
        let prevOffset = (previous.offset.isNumeric && previous.offset.seconds.isFinite) ? previous.offset.seconds : 0
        let prevEnd = (previous.dts.seconds + prevOffset + prevDuration) - origin.seconds
        guard prevEnd.isFinite, prevEnd >= 0 else { return nil }

        guard let raw = packet.corePacket?.pointee else { return prevEnd }
        let decodeTimestamp = raw.dts == Int64.min ? (packet.assetTrack.mediaType == .audio ? raw.pts : Int64.min) : raw.dts
        guard decodeTimestamp != Int64.min else { return prevEnd }
        let dts = packet.timebase.cmtime(for: decodeTimestamp)
        guard dts.isNumeric, dts.seconds.isFinite else { return prevEnd }
        let gap = dts.seconds - previous.dts.seconds
        if dts < previous.dts || gap > max(Self.minimumEpochStep, prevDuration * 2) {
            return prevEnd
        }
        let pktDur = packet.timebase.cmtime(for: max(0, packet.duration)).seconds
        let safePktDur = (pktDur.isFinite && pktDur > 0) ? pktDur : prevDuration
        let pktEnd = (dts.seconds + prevOffset + safePktDur) - origin.seconds
        return (pktEnd.isFinite && pktEnd >= prevEnd) ? pktEnd : prevEnd
    }

    /// Elapsed presentation time through the end of the previous packet on
    /// `stream`, used to align a lazily-fetched or disjoint mid-stream live
    /// schedule onto the continuous presentation timeline.
    func elapsedEndSecondsBefore(stream index: Int32) -> TimeInterval? {
        guard let previous = streams[index],
              let origin = initialDTS[index], origin.isNumeric,
              previous.dts.seconds.isFinite else { return nil }
        let prevDuration = (previous.duration.isFinite && previous.duration > 0) ? previous.duration : 0
        let prevOffset = (previous.offset.isNumeric && previous.offset.seconds.isFinite) ? previous.offset.seconds : 0
        let elapsed = (previous.dts.seconds + prevOffset + prevDuration) - origin.seconds
        return elapsed.isFinite && elapsed >= 0 ? elapsed : nil
    }

    /// A forward jump starts a new epoch when the packet crosses this stream's
    /// next tagged `#EXT-X-DISCONTINUITY` position. With a known schedule the
    /// tag, not the packet gap, decides: a short jump (0.8 s) across a tagged
    /// boundary is still a boundary. Without one the step itself must be far
    /// larger than a normal inter-packet gap (an unknown schedule).
    private func isForwardDiscontinuityJump(_ dts: CMTime, previous: Stream,
                                            index: Int32, cursor: Int) -> Bool {
        let seconds = dts.seconds
        guard seconds.isFinite, previous.dts.seconds.isFinite else { return false }
        let gap = seconds - previous.dts.seconds
        let extendsBoundary = gap > max(Self.minimumEpochStep, previous.duration * 2)
        let crossing = crossesScheduledBoundary(dts, index: index, cursor: cursor)
        // The sibling stream already crossed this stream's next tagged
        // boundary. A real jump (however short) belongs to the same epoch
        // transition; a normal inter-packet step does not.
        let siblingCrossed = lastCrossedBoundary == cursor
        if previous.offset != offset {
            // The tag's playlist position is derived from `#EXTINF` and can
            // sit a hair before the segment's real end. A normal packet near
            // it is not the jump: without a real step (or the sibling already
            // crossing this tag) it must stay on the current epoch.
            return ((crossing || siblingCrossed) && extendsBoundary)
                || gap > max(Self.forwardJumpTolerance, previous.duration * 2)
        }
        // Without a playlist position only an implausible step can start an
        // epoch, and it cannot be anchored anyway.
        guard crossing || siblingCrossed else { return false }
        return extendsBoundary
    }

    /// The offset that maps this packet onto the next tagged boundary. The
    /// first stream to reach the boundary computes it from its own origin;
    /// every later stream at the same boundary reuses it, so a short forward
    /// jump cannot split the audio and video timelines.
    private mutating func discontinuityOffset(dts: CMTime, index: Int32, cursor: Int) -> CMTime? {
        guard discontinuities.indices.contains(cursor) else { return nil }
        if let anchored = anchorOffsets[cursor] { return anchored }
        guard let origin = initialDTS[index], origin.isNumeric, dts.isNumeric else { return nil }
        let anchored = origin + discontinuities[cursor] - dts
        anchorOffsets[cursor] = anchored
        return anchored
    }

    /// Whether `dts` reached the raw position of the next tagged
    /// discontinuity on this stream's timeline. `initialDTS[index]` is the
    /// decode origin in that stream's timebase, so the tag's playlist
    /// position maps straight onto it.
    private func crossesScheduledBoundary(_ dts: CMTime, index: Int32, cursor: Int) -> Bool {
        guard discontinuities.indices.contains(cursor),
              let origin = initialDTS[index], origin.isNumeric, dts.seconds.isFinite
        else { return false }
        return dts.seconds + Self.boundaryTolerance >= origin.seconds + discontinuities[cursor].seconds
    }
}


/// `AVFormatContext.io_open` as declared by libavformat 6.1.
typealias HLSIOOpenFunction = @convention(c) (
    UnsafeMutablePointer<AVFormatContext>?,
    UnsafeMutablePointer<UnsafeMutablePointer<AVIOContext>?>?,
    UnsafePointer<CChar>?,
    Int32,
    UnsafeMutablePointer<OpaquePointer?>?
) -> Int32

/// `AVFormatContext.io_close2` as declared by libavformat 6.1.
typealias HLSIOClose2Function = @convention(c) (
    UnsafeMutablePointer<AVFormatContext>?,
    UnsafeMutablePointer<AVIOContext>?
) -> Int32

/// `AVFormatContext.io_open` hook. It is installed on the item's own format
/// context, whose `opaque` slot carries the item, before the input opens, so
/// every playlist and segment FFmpeg opens is recorded with its effective URL.
private func hlsTrackedIOOpen(
    _ s: UnsafeMutablePointer<AVFormatContext>?,
    _ pb: UnsafeMutablePointer<UnsafeMutablePointer<AVIOContext>?>?,
    _ url: UnsafePointer<CChar>?,
    _ flags: Int32,
    _ options: UnsafeMutablePointer<OpaquePointer?>?
) -> Int32 {
    guard let s, let url, let opaque = s.pointee.opaque else {
        return AVError.invalidArgument.code
    }
    let item = Unmanaged<MEPlayerItem>.fromOpaque(opaque).takeUnretainedValue()
    return item.openTrackedURL(s, pb, url: String(cString: url), flags: flags, options: options)
}

/// `AVFormatContext.io_close2` hook. Captures any `#EXTM3U` playlist still in
/// FFmpeg's AVIO buffer right before FFmpeg closes it, so live media playlists
/// opened via a master manifest are parsed with zero extra HTTP requests.
private func hlsTrackedIOClose2(
    _ s: UnsafeMutablePointer<AVFormatContext>?,
    _ pb: UnsafeMutablePointer<AVIOContext>?
) -> Int32 {
    guard let s, let opaque = s.pointee.opaque else {
        return pb.map { avio_close($0) } ?? 0
    }
    let item = Unmanaged<MEPlayerItem>.fromOpaque(opaque).takeUnretainedValue()
    return item.closeTrackedIO(s, pb)
}

/// `AVIOInterruptCB` callback for the optional playlist refetch: a monotonic
/// wall-clock deadline in addition to the item's own interrupt flag. FFmpeg
/// polls it while a protocol waits for the network, so a trickling response
/// cannot hold playback startup open.
private func hlsPlaylistFetchInterrupt(_ opaque: UnsafeMutableRawPointer?) -> Int32 {
    guard let opaque else { return 0 }
    let state = Unmanaged<HLSPlaylistFetchState>.fromOpaque(opaque).takeUnretainedValue()
    if CACurrentMediaTime() >= state.deadline { return 1 }
    return state.item.isIOInterrupted() ? 1 : 0
}

private final class HLSPlaylistFetchState: @unchecked Sendable {
    let item: MEPlayerItem
    let deadline: CFTimeInterval

    init(item: MEPlayerItem, deadline: CFTimeInterval) {
        self.item = item
        self.deadline = deadline
    }
}

/// One `io_open` FFmpeg performed through the item's format context.
struct HLSIOOpenEntry {
    let requested: String
    /// The HTTP protocol's `location` option: the effective URL after
    /// redirects. Absent for local files and custom transports.
    let resolved: String?

    func url(relativeTo base: URL?) -> URL? {
        if let resolved, let url = URL(string: resolved), url.scheme != nil { return url }
        if let url = URL(string: requested), url.scheme != nil { return url }
        if requested.hasPrefix("/") { return URL(fileURLWithPath: requested) }
        guard let base else { return nil }
        return URL(string: requested, relativeTo: base)?.absoluteURL
    }
}

/// Records the URLs FFmpeg opens through the item's format context so the
/// discontinuity schedule is resolved from the rendition FFmpeg actually
/// plays. The hook runs on the demux thread; the resolver reads it on the open
/// thread, so entries are locked and bounded.
final class HLSIOOpenTracker: @unchecked Sendable {
    private struct TrackedContext {
        let pb: UnsafeMutablePointer<AVIOContext>
        let entry: HLSIOOpenEntry
        let sequence: UInt64
    }

    private let lock = NSLock()
    private var entries = [HLSIOOpenEntry]()
    private var openContexts = [UInt: TrackedContext]()
    private var openContextOrder = [(key: UInt, sequence: UInt64)]()
    private var openContextOrderHead = 0
    private var nextContextSequence: UInt64 = 0
    private var bufferedPlaylists = [String: HLSPlaylistFetch]()
    private var freshPlaylistKeys = Set<String>()
    private static let limit = 64
    private static let playlistCacheLimit = 32

    func reset() {
        lock.withLock {
            entries.removeAll()
            openContexts.removeAll()
            openContextOrder.removeAll()
            openContextOrderHead = 0
            bufferedPlaylists.removeAll()
            freshPlaylistKeys.removeAll()
        }
    }

    func clearOpenContexts() {
        lock.withLock {
            openContexts.removeAll()
            openContextOrder.removeAll()
            openContextOrderHead = 0
        }
    }

    func append(requested: String, resolved: String?) {
        lock.withLock {
            guard entries.count < Self.limit else { return }
            entries.append(HLSIOOpenEntry(requested: requested, resolved: resolved))
        }
    }

    func trackOpenContext(_ pb: UnsafeMutablePointer<AVIOContext>, requested: String, resolved: String?) {
        let key = UInt(bitPattern: pb)
        let entry = HLSIOOpenEntry(requested: requested, resolved: resolved)
        lock.withLock {
            nextContextSequence &+= 1
            let sequence = nextContextSequence
            if openContexts[key] == nil {
                while openContexts.count >= Self.limit {
                    var evicted = false
                    while openContextOrderHead < openContextOrder.count {
                        let oldest = openContextOrder[openContextOrderHead]
                        openContextOrderHead += 1
                        if openContexts[oldest.key]?.sequence == oldest.sequence {
                            openContexts.removeValue(forKey: oldest.key)
                            evicted = true
                            break
                        }
                    }
                    if openContextOrderHead >= 64, openContextOrderHead * 2 >= openContextOrder.count {
                        openContextOrder.removeFirst(openContextOrderHead)
                        openContextOrderHead = 0
                    }
                    if !evicted {
                        if let oldestKey = openContexts.min(by: { $0.value.sequence < $1.value.sequence })?.key {
                            openContexts.removeValue(forKey: oldestKey)
                        } else {
                            break
                        }
                    }
                }
            }
            openContexts[key] = TrackedContext(pb: pb, entry: entry, sequence: sequence)
            openContextOrder.append((key: key, sequence: sequence))
        }
    }

    func takeOpenContext(_ pb: UnsafeMutablePointer<AVIOContext>) -> HLSIOOpenEntry? {
        let key = UInt(bitPattern: pb)
        return lock.withLock {
            let entry = openContexts.removeValue(forKey: key)?.entry
            if openContexts.isEmpty {
                openContextOrder.removeAll()
                openContextOrderHead = 0
            }
            return entry
        }
    }

    var openContextCountForTesting: Int {
        lock.withLock { openContexts.count }
    }

    func recordBufferedPlaylist(_ text: String, entry: HLSIOOpenEntry, base: URL) {
        let effectiveURL = entry.url(relativeTo: base)
        let requestedURL: URL? = {
            if let url = URL(string: entry.requested), url.scheme != nil { return url }
            if entry.requested.hasPrefix("/") { return URL(fileURLWithPath: entry.requested) }
            return URL(string: entry.requested, relativeTo: base)?.absoluteURL
        }()
        let fetch = HLSPlaylistFetch(text: text, resolved: effectiveURL ?? requestedURL)
        lock.withLock {
            if bufferedPlaylists.count >= Self.playlistCacheLimit {
                bufferedPlaylists.removeAll()
                freshPlaylistKeys.removeAll()
            }
            if let effectiveURL {
                bufferedPlaylists[effectiveURL.absoluteString] = fetch
                freshPlaylistKeys.insert(effectiveURL.absoluteString)
            }
            if let requestedURL {
                bufferedPlaylists[requestedURL.absoluteString] = fetch
                freshPlaylistKeys.insert(requestedURL.absoluteString)
            }
        }
    }

    /// Returns any playlist captured in RAM for `url` either on `io_close2` or
    /// still buffered in a keep-alive `AVIOContext` opened by FFmpeg (demux
    /// thread only while open).
    func bufferedPlaylist(for url: URL, base: URL) -> HLSPlaylistFetch? {
        let key = url.absoluteString
        let (cached, liveContexts) = lock.withLock { () -> (HLSPlaylistFetch?, [TrackedContext]) in
            if let hit = bufferedPlaylists[key] {
                freshPlaylistKeys.remove(key)
                return (hit, [])
            }
            return (nil, Array(openContexts.values))
        }
        if let cached { return cached }
        for ctx in liveContexts {
            // With FFmpeg's http_persistent keep-alive, a single playlist AVIOContext
            // can be reused across multiple variant URLs without re-invoking io_open.
            // Check its current HTTP `location` option first so a reused context never
            // attributes a sibling variant's buffer to `url`.
            var currentLocation: String?
            var rawLocation: UnsafeMutablePointer<UInt8>?
            if av_opt_get(ctx.pb, "location", AV_OPT_SEARCH_CHILDREN, &rawLocation) >= 0, let rawLocation {
                currentLocation = String(cString: UnsafeRawPointer(rawLocation).assumingMemoryBound(to: CChar.self))
                av_free(rawLocation)
            }
            if let currentLocation, !currentLocation.isEmpty {
                guard currentLocation == key else { continue }
            } else {
                let effective = ctx.entry.url(relativeTo: base)
                let requested: URL? = {
                    if let u = URL(string: ctx.entry.requested), u.scheme != nil { return u }
                    if ctx.entry.requested.hasPrefix("/") { return URL(fileURLWithPath: ctx.entry.requested) }
                    return URL(string: ctx.entry.requested, relativeTo: base)?.absoluteURL
                }()
                guard effective?.absoluteString == key || requested?.absoluteString == key else { continue }
            }
            if let text = hlsBufferedPlaylist(ctx.pb) {
                let resolved = currentLocation.flatMap(URL.init(string:)) ?? ctx.entry.url(relativeTo: base) ?? url
                return HLSPlaylistFetch(text: text, resolved: resolved)
            }
        }
        return nil
    }

    /// Consumes a playlist newly captured via `io_close2` since the last read.
    func takeFreshBufferedPlaylist(for url: URL) -> HLSPlaylistFetch? {
        let key = url.absoluteString
        return lock.withLock {
            guard freshPlaylistKeys.remove(key) != nil else { return nil }
            return bufferedPlaylists[key]
        }
    }

    func snapshot() -> [HLSIOOpenEntry] {
        lock.withLock { entries }
    }
}

/// One playlist fetch: the manifest text and the URL it was actually served
/// from after redirects.
struct HLSPlaylistFetch {
    let text: String
    let resolved: URL?
}

private struct HLSDiscontinuityResolution {
    let schedule: HLSPlaylistSchedule?
    let mediaPlaylistURL: URL?
}

/// The optional discovery of `#EXT-X-DISCONTINUITY` positions gets one shared
/// wall-clock budget, small enough that a slow playlist refetch never holds
/// playback startup open.
private let hlsScheduleFetchBudget: CFTimeInterval = 1.5

/// Minimum spacing between two uninterrupted-playback schedule refreshes, so a
/// single appended segment cannot make the demux thread refetch per packet.
private let hlsScheduleRefreshCooldown: CFTimeInterval = 1.0

/// A media playlist's segment timeline. Discontinuity boundaries are keyed by
/// media sequence and discontinuity sequence, so a reloaded live window can be
/// re-aligned onto the positions playback already used.
struct HLSPlaylistSchedule {
    struct Segment {
        /// `#EXT-X-MEDIA-SEQUENCE` of this segment.
        let mediaSequence: Int
        /// Offset from the first segment in this snapshot.
        let start: TimeInterval
        let duration: TimeInterval
    }

    struct Boundary {
        /// Media sequence of the first segment after the tag.
        let mediaSequence: Int
        /// `#EXT-X-DISCONTINUITY-SEQUENCE` of the first segment after the tag.
        let discontinuitySequence: Int
        /// Offset from the first segment in this snapshot.
        let position: TimeInterval
    }

    let segments: [Segment]
    let boundaries: [Boundary]
    let isComplete: Bool

    /// The position of the segment FFmpeg starts reading at, mirroring
    /// `select_cur_seq_no` exactly: `live_start_index >= 0` picks that
    /// zero-based segment (clamped to the last), a negative value counts from
    /// the end (`max(0, count + index)`), and a completed playlist starts at
    /// its first segment.
    func startPosition(liveStartIndex: Int) -> TimeInterval {
        guard !isComplete, !segments.isEmpty else { return 0 }
        let lastIndex = segments.count - 1
        if liveStartIndex >= 0 {
            return segments[min(liveStartIndex, lastIndex)].start
        }
        // `count + a negative index` cannot overflow. Only the positive
        // branch above could, and it is clamped before any add.
        return segments[max(segments.count + liveStartIndex, 0)].start
    }

    /// Playlist-relative positions of the boundaries ahead of the playback
    /// start. A boundary exactly at the start begins the start segment's
    /// epoch; there is no jump to anchor for it. Positions are offsets from
    /// the segment playback starts at, not from the first row of a live
    /// window: FFmpeg skips `startPosition(liveStartIndex:)` seconds of
    /// `#EXTINF` before its first packet.
    func discontinuityPositions(relativeTo start: TimeInterval) -> [TimeInterval] {
        boundaries.map(\.position).filter { $0 > start + 0.001 }.sorted().map { $0 - start }
    }

    /// Aligns a reloaded snapshot onto this one by the first shared media
    /// sequence, or by advancing contiguously past the previous window when a
    /// live playlist slides completely past the prior snapshot, so positions
    /// stay absolute to the playback start.
    func merged(
        with newer: HLSPlaylistSchedule,
        elapsedSinceStart: TimeInterval? = nil,
        scheduleStart: TimeInterval = 0
    ) -> HLSPlaylistSchedule {
        let shift: TimeInterval
        if let shared = segments.first(where: { segment in
            newer.segments.contains { $0.mediaSequence == segment.mediaSequence }
        }), let newerShared = newer.segments.first(where: { $0.mediaSequence == shared.mediaSequence }) {
            shift = shared.start - newerShared.start
        } else if let lastOld = segments.last,
                  let firstNew = newer.segments.first,
                  firstNew.mediaSequence > lastOld.mediaSequence
        {
            let contiguousEnd = lastOld.start + lastOld.duration
            let anchor: TimeInterval
            if firstNew.mediaSequence == lastOld.mediaSequence + 1 {
                anchor = contiguousEnd
            } else if let elapsedSinceStart, elapsedSinceStart.isFinite {
                anchor = max(contiguousEnd, scheduleStart + elapsedSinceStart)
            } else {
                anchor = contiguousEnd
            }
            shift = anchor - firstNew.start
        } else {
            return newer
        }
        var mergedSegments = newer.segments.map {
            Segment(mediaSequence: $0.mediaSequence, start: $0.start + shift, duration: $0.duration)
        }
        var mergedBoundaries = newer.boundaries.map {
            Boundary(mediaSequence: $0.mediaSequence, discontinuitySequence: $0.discontinuitySequence,
                     position: $0.position + shift)
        }
        // A slide that pruned the window must not drop a boundary playback has
        // not crossed yet. Match by mediaSequence so a new discontinuity on a
        // later segment is not collapsed when `#EXT-X-DISCONTINUITY-SEQUENCE`
        // is omitted.
        for boundary in boundaries where !mergedBoundaries.contains(where: {
            $0.mediaSequence == boundary.mediaSequence
        }) {
            mergedBoundaries.append(boundary)
        }
        mergedSegments.sort { $0.start < $1.start }
        mergedBoundaries.sort { $0.position < $1.position }
        return HLSPlaylistSchedule(segments: mergedSegments, boundaries: mergedBoundaries,
                                   isComplete: newer.isComplete)
    }
}

/// The primary media playlist is usually still in FFmpeg's AVIO buffer.
/// Read that snapshot without another fetch or changing the demuxer's cursor.
/// A master playlist is resolved to the media playlist FFmpeg opens, because
/// its `#EXT-X-DISCONTINUITY` tags live in the rendition rather than in the
/// master. Both the snapshot and the fallback fetches are byte- and
/// time-bounded, and relative variant URIs resolve against the URL FFmpeg
/// actually opened after redirects.
private extension MEPlayerItem {
    func hlsDiscontinuitySchedule(_ io: UnsafeMutablePointer<AVIOContext>?, url: URL,
                                  options: KSOptions, isCustomIO: Bool) -> HLSDiscontinuityResolution {
        // One wall-clock budget covers the whole optional discovery. A
        // trickling response aborts inside the interrupt callback instead of
        // holding startup open, and later candidates are skipped once it is
        // spent.
        let deadline = CACurrentMediaTime() + hlsScheduleFetchBudget
        let entries = hlsIOOpenTracker.snapshot()
        // A custom transport opens no URL for its own master, so the first
        // tracked open is one of its children: only the caller's URL can serve
        // as the master's base. Otherwise the first tracked open is the input
        // itself and its resolved location follows redirects.
        let rawInputURL = isCustomIO ? hlsPlaylistBaseURL(url)
            : (entries.first?.url(relativeTo: nil) ?? hlsPlaylistBaseURL(url))
        let inputURL = hlsAllowsPlaylistURL(rawInputURL, forRootURL: self.url) ? rawInputURL : self.url
        var candidates = [URL]()
        let buffered = hlsBufferedPlaylist(io)
        if let buffered, hlsIsMasterPlaylist(buffered) {
            let variants = hlsMediaPlaylistURLs(inMaster: buffered, relativeTo: inputURL, rootURL: self.url)
            // The rendition FFmpeg actually reads comes first: its selected
            // stream belongs to that variant's program, and only its media
            // playlist carries the discontinuity tags playback will cross.
            if let selected = hlsSelectedVariantURL(variants: variants) {
                candidates.append(selected)
            }
            candidates.append(contentsOf: hlsOpenedPlaylistURLs(entries, relativeTo: url, excluding: inputURL))
            candidates.append(contentsOf: variants)
        } else if let buffered, let schedule = parseHLSMediaPlaylist(buffered) {
            // The input itself is the media playlist FFmpeg plays.
            let mediaURL = hlsAllowsPlaylistURL(inputURL, forRootURL: self.url) ? inputURL : nil
            return HLSDiscontinuityResolution(schedule: schedule, mediaPlaylistURL: mediaURL)
        } else if !isCustomIO, hlsAllowsPlaylistURL(inputURL, forRootURL: self.url) {
            // The AVIO buffer no longer holds the whole playlist: refetch it.
            candidates.append(inputURL)
        }
        // The playlists FFmpeg actually opened, in order (after redirects),
        // even when the master is not re-readable or a listed variant became
        // unavailable.
        candidates.append(contentsOf: hlsOpenedPlaylistURLs(entries, relativeTo: url, excluding: inputURL))
        var seen = Set<String>()
        for candidate in candidates {
            guard CACurrentMediaTime() < deadline else { break }
            guard hlsAllowsPlaylistURL(candidate, forRootURL: self.url) else { continue }
            guard seen.insert(candidate.absoluteString).inserted else { continue }
            if let resolution = fetchHLSPlaylistSchedule(candidate, options: options, deadline: deadline) {
                return resolution
            }
        }
        return HLSDiscontinuityResolution(schedule: nil, mediaPlaylistURL: nil)
    }

    /// Zero-network schedule resolution for clean live HLS startup: extracts
    /// any media playlist already buffered in FFmpeg's root or tracked child
    /// `AVIOContext`s (master -> variant), and always preserves the selected
    /// media playlist URL so later `#EXT-X-DISCONTINUITY` reloads refresh cleanly.
    func hlsLocalDiscontinuitySchedule(_ io: UnsafeMutablePointer<AVIOContext>?, url: URL,
                                       isCustomIO: Bool) -> HLSDiscontinuityResolution {
        let entries = hlsIOOpenTracker.snapshot()
        let rawInputURL = isCustomIO ? hlsPlaylistBaseURL(url)
            : (entries.first?.url(relativeTo: nil) ?? hlsPlaylistBaseURL(url))
        let inputURL = hlsAllowsPlaylistURL(rawInputURL, forRootURL: self.url) ? rawInputURL : self.url
        let buffered = hlsBufferedPlaylist(io)
        var candidates = [URL]()
        var selectedVariant: URL?
        if let buffered, hlsIsMasterPlaylist(buffered) {
            let variants = hlsMediaPlaylistURLs(inMaster: buffered, relativeTo: inputURL, rootURL: self.url)
            if let selected = hlsSelectedVariantURL(variants: variants),
               hlsAllowsPlaylistURL(selected, forRootURL: self.url) {
                selectedVariant = selected
                // When FFmpeg's selected stream identifies the exact variant
                // playlist it is playing, never substitute a sibling variant's
                // cached buffer or URL (e.g. when http_persistent reused one
                // AVIOContext across sibling variants during open).
                if let cached = hlsIOOpenTracker.bufferedPlaylist(for: selected, base: self.url),
                   !hlsIsMasterPlaylist(cached.text),
                   let schedule = parseHLSMediaPlaylist(cached.text) {
                    let resolved = cached.resolved.flatMap { hlsAllowsPlaylistURL($0, forRootURL: self.url) ? $0 : nil } ?? selected
                    return HLSDiscontinuityResolution(schedule: schedule, mediaPlaylistURL: resolved)
                }
                return HLSDiscontinuityResolution(schedule: nil, mediaPlaylistURL: selected)
            }
            candidates.append(contentsOf: hlsOpenedPlaylistURLs(entries, relativeTo: url, excluding: inputURL))
            candidates.append(contentsOf: variants)
        } else if let buffered, let schedule = parseHLSMediaPlaylist(buffered) {
            let mediaURL = hlsAllowsPlaylistURL(inputURL, forRootURL: self.url) ? inputURL : nil
            return HLSDiscontinuityResolution(schedule: schedule, mediaPlaylistURL: mediaURL)
        } else if !isCustomIO, hlsAllowsPlaylistURL(inputURL, forRootURL: self.url) {
            candidates.append(inputURL)
        }
        if selectedVariant == nil {
            candidates.append(contentsOf: hlsOpenedPlaylistURLs(entries, relativeTo: url, excluding: inputURL))
            // A large (>32 KiB) direct media playlist served via KSOptions.process
            // overflows the initial AVIO buffer and opens no child playlist URLs.
            // Preserve `inputURL` as the refresh fallback (zero startup fetches)
            // so later HTTP reloads still update the discontinuity schedule.
            if isCustomIO, buffered == nil, hlsAllowsPlaylistURL(inputURL, forRootURL: self.url) {
                candidates.append(inputURL)
            }
        }

        var seen = Set<String>()
        var fallbackMediaURL: URL?
        for candidate in candidates {
            guard hlsAllowsPlaylistURL(candidate, forRootURL: self.url) else { continue }
            guard seen.insert(candidate.absoluteString).inserted else { continue }
            if fallbackMediaURL == nil {
                fallbackMediaURL = candidate
            }
            if let cached = hlsIOOpenTracker.bufferedPlaylist(for: candidate, base: self.url),
               !hlsIsMasterPlaylist(cached.text),
               let schedule = parseHLSMediaPlaylist(cached.text) {
                let resolved = cached.resolved.flatMap { hlsAllowsPlaylistURL($0, forRootURL: self.url) ? $0 : nil } ?? candidate
                return HLSDiscontinuityResolution(schedule: schedule, mediaPlaylistURL: resolved)
            }
        }
        return HLSDiscontinuityResolution(schedule: nil, mediaPlaylistURL: fallbackMediaURL)
    }

    private func applyRefreshedHLSDiscontinuitySchedule(
        _ schedule: HLSPlaylistSchedule,
        for packet: Packet?,
        stream index: Int32?,
        triggeredByDiscontinuityLog: Bool = false
    ) {
        let elapsed: TimeInterval? = {
            if let packet, let index {
                return hlsTimeline.elapsedBeforeDiscontinuity(for: packet, stream: index)
            }
            return index.flatMap { hlsTimeline.elapsedEndSecondsBefore(stream: $0) }
        }()
        let merged = hlsSchedule?.merged(
            with: schedule,
            elapsedSinceStart: elapsed,
            scheduleStart: hlsScheduleStart
        ) ?? schedule
        if hlsSchedule == nil {
            let defaultStart = merged.startPosition(liveStartIndex: hlsLiveStartIndex())
            if let elapsed, elapsed > 0,
               let firstBoundary = merged.boundaries.first,
               triggeredByDiscontinuityLog
                   || (packet != nil && index != nil
                       && hlsTimeline.needsScheduleRefresh(for: packet!, stream: index!, scheduleEnd: .infinity))
            {
                let boundaryOffset = firstBoundary.position - defaultStart
                if boundaryOffset <= 0.001 || abs(boundaryOffset - elapsed) > 0.5 {
                    hlsScheduleStart = firstBoundary.position - elapsed
                } else {
                    hlsScheduleStart = defaultStart
                }
            } else {
                hlsScheduleStart = defaultStart
            }
        }
        hlsSchedule = merged
        hlsScheduleIsComplete = merged.isComplete
        hlsDiscontinuities = merged.discontinuityPositions(relativeTo: hlsScheduleStart)
            .map { CMTime(seconds: $0) }
        if !hlsDiscontinuities.isEmpty {
            hasHLSDiscontinuity = true
        }
    }

    /// Re-reads an EVENT/live media playlist and merges the new snapshot by
    /// media sequence, so boundaries keep their playlist positions as the
    /// window slides. Returns true when a snapshot was merged.
    @discardableResult
    func refreshHLSDiscontinuitySchedule(
        options: KSOptions,
        for packet: Packet? = nil,
        stream index: Int32? = nil,
        triggeredByDiscontinuityLog: Bool = false
    ) -> Bool {
        guard !hlsScheduleIsComplete, let url = hlsScheduleURL,
              hlsAllowsPlaylistURL(url, forRootURL: self.url) else { return false }
        hlsScheduleRefreshTime = CACurrentMediaTime()
        let deadline = hlsScheduleRefreshTime + hlsScheduleFetchBudget
        guard let fetched = fetchHLSPlaylistSchedule(url, options: options, deadline: deadline),
              let schedule = fetched.schedule else { return false }
        applyRefreshedHLSDiscontinuitySchedule(
            schedule,
            for: packet,
            stream: index,
            triggeredByDiscontinuityLog: triggeredByDiscontinuityLog
        )
        return true
    }

    /// Refreshes an open EVENT/live schedule while playback runs uninterrupted.
    /// FFmpeg reloads the media playlist on its own, and the appended segment
    /// can carry a new `#EXT-X-DISCONTINUITY` that the open snapshot does not
    /// know yet. Any freshly-closed playlist FFmpeg already buffered is merged
    /// with zero extra network requests; otherwise packets past the known
    /// schedule, a logged discontinuity tag, or an actual timestamp jump/reset
    /// trigger a bounded refetch.
    func refreshOpenHLSDiscontinuityScheduleIfNeeded(for packet: Packet, stream index: Int32,
                                                     options: KSOptions,
                                                     httpStatus: DemuxHTTPStatus) {
        guard !hlsScheduleIsComplete, let scheduleURL = hlsScheduleURL else { return }
        let logSawDiscontinuity = httpStatus.hasHLSDiscontinuity
        if logSawDiscontinuity {
            httpStatus.hasHLSDiscontinuity = false
            hasHLSDiscontinuity = true
        }
        if let cached = hlsIOOpenTracker.takeFreshBufferedPlaylist(for: scheduleURL),
           !hlsIsMasterPlaylist(cached.text),
           let schedule = parseHLSMediaPlaylist(cached.text) {
            applyRefreshedHLSDiscontinuitySchedule(
                schedule,
                for: packet,
                stream: index,
                triggeredByDiscontinuityLog: logSawDiscontinuity
            )
            hlsTimeline.updateDiscontinuities(hlsDiscontinuities)
            return
        }
        guard logSawDiscontinuity || CACurrentMediaTime() - hlsScheduleRefreshTime >= hlsScheduleRefreshCooldown else { return }
        let scheduleEnd = hlsSchedule != nil ? hlsKnownScheduleEnd() : .infinity
        guard logSawDiscontinuity || hlsTimeline.needsScheduleRefresh(
            for: packet, stream: index, scheduleEnd: scheduleEnd
        ) else { return }
        if refreshHLSDiscontinuitySchedule(
            options: options,
            for: packet,
            stream: index,
            triggeredByDiscontinuityLog: logSawDiscontinuity
        ) {
            hlsTimeline.updateDiscontinuities(hlsDiscontinuities)
        }
    }

    /// The end of the last segment in the current snapshot, relative to the
    /// segment playback starts at.
    func hlsKnownScheduleEnd() -> TimeInterval {
        guard let last = hlsSchedule?.segments.last else { return 0 }
        return last.start + last.duration - hlsScheduleStart
    }

    /// The master variant whose playlist FFmpeg reads: the selected video (or
    /// audio) stream belongs to that variant's `AVProgram`, and FFmpeg creates
    /// the programs in master-variant order.
    func hlsSelectedVariantURL(variants: [URL]) -> URL? {
        guard !variants.isEmpty, let formatCtx else { return nil }
        let selected = assetTracks.first { $0.mediaType == .video && $0.isEnabled }
            ?? assetTracks.first { $0.mediaType == .audio && $0.isEnabled }
        guard let streamIndex = selected?.trackID else { return nil }
        for i in 0 ..< Int(formatCtx.pointee.nb_programs) {
            guard let program = formatCtx.pointee.programs[i],
                  let streams = program.pointee.stream_index else { continue }
            let contains = (0 ..< Int(program.pointee.nb_stream_indexes)).contains {
                streams[$0] == streamIndex
            }
            guard contains else { continue }
            return variants.indices.contains(i) ? variants[i] : nil
        }
        return nil
    }

    /// Playlists FFmpeg opened (after redirects), skipping the input/master
    /// itself and any URL that violates the root media URL's local/remote policy.
    func hlsOpenedPlaylistURLs(_ entries: [HLSIOOpenEntry], relativeTo base: URL,
                               excluding excluded: URL) -> [URL] {
        entries.compactMap { entry in
            guard let opened = entry.url(relativeTo: base), hlsLooksLikePlaylist(opened),
                  hlsAllowsPlaylistURL(opened, forRootURL: self.url),
                  opened.absoluteString != excluded.absoluteString,
                  opened.path != excluded.path
            else { return nil }
            return opened
        }
    }

    /// The URL FFmpeg opened, which is also the base for a master playlist's
    /// relative variant URIs. `formatCtx.url` follows redirects; the caller's
    /// URL is the fallback for local paths and non-URL inputs.
    func hlsPlaylistBaseURL(_ fallback: URL) -> URL {
        guard let opened = formatCtx?.pointee.url else { return fallback }
        let value = String(cString: opened)
        guard let url = URL(string: value), hlsAllowsPlaylistURL(url, forRootURL: self.url) else { return fallback }
        return url
    }

    /// FFmpeg's HLS demuxer picks the segment where live playback starts with
    /// `live_start_index` (default -3). The schedule is relative to that
    /// segment, not to the first row of a live window.
    func hlsLiveStartIndex() -> Int {
        guard let privData = formatCtx?.pointee.priv_data else { return -3 }
        var value: Int64 = -3
        if av_opt_get_int(privData, "live_start_index", 0, &value) < 0 { return -3 }
        return Int(clamping: value)
    }

    /// Fetches one playlist (or a master and, at depth 1, its variants) and
    /// returns the media schedule. Depth 1 stops a master from recursing.
    func fetchHLSPlaylistSchedule(_ url: URL, options: KSOptions, deadline: CFTimeInterval,
                                  allowMasterExpansion: Bool = true) -> HLSDiscontinuityResolution? {
        guard CACurrentMediaTime() < deadline,
              hlsAllowsPlaylistURL(url, forRootURL: self.url),
              let playlist = fetchHLSPlaylist(url, options: options, deadline: deadline) else { return nil }
        let resolved = playlist.resolved.flatMap { hlsAllowsPlaylistURL($0, forRootURL: self.url) ? $0 : nil } ?? url
        if hlsIsMasterPlaylist(playlist.text) {
            guard allowMasterExpansion else { return nil }
            let variants = hlsMediaPlaylistURLs(inMaster: playlist.text, relativeTo: resolved, rootURL: self.url)
            // A refetched master still must not hand the schedule to the first
            // listed variant when playback reads another rendition.
            var ordered = [URL]()
            if let selected = hlsSelectedVariantURL(variants: variants) {
                ordered.append(selected)
            }
            ordered.append(contentsOf: variants)
            var seen = Set<String>()
            for variant in ordered where seen.insert(variant.absoluteString).inserted {
                guard CACurrentMediaTime() < deadline else { break }
                if let schedule = fetchHLSPlaylistSchedule(variant, options: options, deadline: deadline,
                                                           allowMasterExpansion: false) {
                    return schedule
                }
            }
            return nil
        }
        guard let schedule = parseHLSMediaPlaylist(playlist.text) else { return nil }
        return HLSDiscontinuityResolution(schedule: schedule, mediaPlaylistURL: resolved)
    }
}

extension MEPlayerItem {
    /// Reads one playlist under the root URL's protocol and credential policy.
    func fetchHLSPlaylist(_ url: URL, options: KSOptions, deadline: CFTimeInterval,
                          limit: Int = 1 << 20) -> HLSPlaylistFetch? {
        guard hlsAllowsPlaylistURL(url, forRootURL: self.url) else { return nil }
        guard CACurrentMediaTime() < deadline else { return nil }
        if !url.isFileURL {
            return fetchHTTPPlaylist(url, options: options, deadline: deadline, limit: limit)
        }
        var avOptions = options.inputFormatOptions(for: url, rootURL: self.url).avOptions
        defer { av_dict_free(&avOptions) }
        let state = HLSPlaylistFetchState(item: self, deadline: deadline)
        defer { withExtendedLifetime(state) {} }
        var interrupt = AVIOInterruptCB()
        interrupt.opaque = Unmanaged.passUnretained(state).toOpaque()
        interrupt.callback = hlsPlaylistFetchInterrupt
        var io: UnsafeMutablePointer<AVIOContext>?
        guard avio_open2(&io, url.path, AVIO_FLAG_READ, &interrupt, &avOptions) >= 0, let io else { return nil }
        defer { avio_close(io) }
        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 16 * 1024)
        while data.count < limit {
            // The interrupt aborts a blocked read, but a protocol that
            // trickles bytes makes every read return: stop between reads too.
            guard CACurrentMediaTime() < deadline, !isIOInterrupted() else { return nil }
            let wanted = min(buffer.count, limit - data.count)
            let read = buffer.withUnsafeMutableBytes { bytes in
                avio_read(io, bytes.bindMemory(to: UInt8.self).baseAddress, Int32(wanted))
            }
            guard read > 0 else { break }
            data.append(contentsOf: buffer.prefix(Int(read)))
        }
        guard CACurrentMediaTime() < deadline, !isIOInterrupted(),
              let text = String(data: data, encoding: .utf8) else { return nil }
        return HLSPlaylistFetch(text: text, resolved: url)
    }

    /// Fetches one HTTP(S) playlist with per-hop origin-scoped headers so a
    /// 3xx redirect from the original origin to a different origin strips
    /// credentials/Referer before sending the redirected request, and a
    /// redirect to a disallowed scheme (such as `file://`) is refused.
    private func fetchHTTPPlaylist(_ url: URL, options: KSOptions, deadline: CFTimeInterval,
                                   limit: Int) -> HLSPlaylistFetch? {
        let remaining = deadline - CACurrentMediaTime()
        guard remaining > 0, !isIOInterrupted() else { return nil }
        guard let fetcher = HLSHTTPPlaylistFetcher(
            item: self,
            rootURL: self.url,
            options: options,
            deadline: deadline,
            limit: limit
        ) else { return nil }
        return fetcher.fetch(url: url)
    }
}

private final class HLSHTTPPlaylistFetcher: NSObject, URLSessionDataDelegate, @unchecked Sendable {
    private let item: MEPlayerItem
    private let rootURL: URL
    private let options: KSOptions
    private let deadline: CFTimeInterval
    private let limit: Int
    private let maxRedirects: Int
    private let sameOriginRedirectsOnly: Bool
    private let lock = NSLock()
    private let finished = DispatchSemaphore(value: 0)
    private var redirectCount = 0
    private var receivedData = Data()
    private var resolvedURL: URL?
    private var failed = false
    private let proxy: URL?
    private let trustAnchors: [SecCertificate]?
    private let clientCredential: URLCredential?

    init?(item: MEPlayerItem, rootURL: URL, options: KSOptions, deadline: CFTimeInterval, limit: Int) {
        self.item = item
        self.rootURL = rootURL
        self.options = options
        self.deadline = deadline
        self.limit = limit
        let format = options.formatContextOptions
        let redirects = (format["max_redirects"] as? Int) ?? (format["max_redirects"] as? String).flatMap(Int.init)
        maxRedirects = max(0, redirects ?? 7)
        // The bundled AVIO HTTP implementation follows redirects internally.
        // URLSession validates each destination before any request is sent.
        sameOriginRedirectsOnly = options.hasCustomFFmpegTransportOptions

        if let value = format["http_proxy"] as? String, !value.isEmpty {
            guard let url = URL(string: value), url.scheme?.lowercased() == "http", url.host != nil else { return nil }
            proxy = url
        } else {
            proxy = nil
        }

        if rootURL.scheme?.lowercased() == "https" {
            if let path = format["ca_file"] as? String, !path.isEmpty {
                let certificates = Self.certificates(at: path)
                guard !certificates.isEmpty else { return nil }
                trustAnchors = certificates
            } else {
                trustAnchors = nil
            }
            if let path = format["cert_file"] as? String, !path.isEmpty {
                let keyPath = (format["key_file"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? path
                let certificates = Self.certificates(at: path)
                guard let certificate = certificates.first,
                      let keyData = try? Data(contentsOf: URL(fileURLWithPath: keyPath)) else { return nil }
                var imported: CFArray?
                guard SecItemImport(keyData as CFData, nil, nil, nil, [], nil, nil, &imported) == errSecSuccess,
                      let keys = imported as? [SecKey], let privateKey = keys.first,
                      let identity = Self.makeIdentity(certificate: certificate, privateKey: privateKey) else { return nil }
                clientCredential = URLCredential(identity: identity, certificates: certificates, persistence: .forSession)
            } else {
                clientCredential = nil
            }
        } else {
            trustAnchors = nil
            clientCredential = nil
        }
    }

    private static func makeIdentity(certificate: SecCertificate, privateKey: SecKey) -> SecIdentity? {
        // SecIdentityCreate is exported by Security.framework since macOS 10.12
        // but is not declared in the macOS 15.5 SDK headers (Xcode 16.4).
        typealias SecIdentityCreateFn = @convention(c) (CFAllocator?, SecCertificate, SecKey) -> Unmanaged<SecIdentity>?
        guard let sym = dlsym(UnsafeMutableRawPointer(bitPattern: -2), "SecIdentityCreate") else {
            return nil
        }
        let create = unsafeBitCast(sym, to: SecIdentityCreateFn.self)
        return create(nil, certificate, privateKey)?.takeRetainedValue()
    }

    private static func certificates(at path: String) -> [SecCertificate] {
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)) else { return [] }
        if let certificate = SecCertificateCreateWithData(nil, data as CFData) {
            return [certificate]
        }
        return String(decoding: data, as: UTF8.self).components(separatedBy: "-----BEGIN CERTIFICATE-----")
            .dropFirst().compactMap { block in
                guard let end = block.range(of: "-----END CERTIFICATE-----"),
                      let bytes = Data(base64Encoded: String(block[..<end.lowerBound]), options: .ignoreUnknownCharacters)
                else { return nil }
                return SecCertificateCreateWithData(nil, bytes as CFData)
            }
    }

    func fetch(url: URL) -> HLSPlaylistFetch? {
        let remaining = max(0.05, deadline - CACurrentMediaTime())
        let config = URLSessionConfiguration.ephemeral
        config.httpShouldSetCookies = false
        config.httpCookieAcceptPolicy = .never
        config.urlCache = nil
        config.requestCachePolicy = .reloadIgnoringLocalAndRemoteCacheData
        config.timeoutIntervalForRequest = min(5.0, remaining)
        config.timeoutIntervalForResource = min(5.0, remaining)
        if let proxy, let host = proxy.host {
            config.connectionProxyDictionary = [
                "HTTPEnable": 1, "HTTPProxy": host, "HTTPPort": proxy.port ?? 80,
                "HTTPSEnable": 1, "HTTPSProxy": host, "HTTPSPort": proxy.port ?? 80,
            ]
        } else if !KSOptions.useSystemHTTPProxy {
            config.connectionProxyDictionary = [:]
        }
        let session = URLSession(configuration: config, delegate: self, delegateQueue: nil)
        defer { session.invalidateAndCancel() }

        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.httpShouldHandleCookies = false
        request.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData
        request.allHTTPHeaderFields = options.httpPlaylistHeaders(for: url, rootURL: rootURL)

        let task = session.dataTask(with: request)
        task.resume()

        while true {
            if finished.wait(timeout: .now() + .milliseconds(50)) == .success {
                break
            }
            if CACurrentMediaTime() >= deadline || item.isIOInterrupted() {
                lock.withLock { failed = true }
                task.cancel()
                _ = finished.wait(timeout: .now() + .milliseconds(250))
                break
            }
        }

        guard CACurrentMediaTime() < deadline, !item.isIOInterrupted() else { return nil }
        let (isFailed, data, finalURL) = lock.withLock { (failed, receivedData, resolvedURL) }
        guard !isFailed, let text = String(data: data, encoding: .utf8) else { return nil }
        return HLSPlaylistFetch(text: text, resolved: finalURL ?? url)
    }

    func urlSession(_: URLSession, task _: URLSessionTask,
                    willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest,
                    completionHandler: @escaping (URLRequest?) -> Void)
    {
        guard CACurrentMediaTime() < deadline, !item.isIOInterrupted(),
              let targetURL = request.url,
              hlsAllowsPlaylistURL(targetURL, forRootURL: rootURL),
              !sameOriginRedirectsOnly || response.url.map({ KSHTTPHeaderSanitizer.isSameOrigin(targetURL, $0) }) == true
        else {
            lock.withLock { failed = true }
            completionHandler(nil)
            return
        }
        let allowed = lock.withLock { () -> Bool in
            guard redirectCount < maxRedirects else {
                failed = true
                return false
            }
            redirectCount += 1
            return true
        }
        guard allowed else {
            completionHandler(nil)
            return
        }
        // Build a fresh request so Foundation never carries origin-scoped
        // headers (Authorization, Cookie, Referer, custom API keys) across
        // origins on redirect.
        var next = URLRequest(url: targetURL)
        next.httpMethod = "GET"
        next.httpShouldHandleCookies = false
        next.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData
        next.allHTTPHeaderFields = options.httpPlaylistHeaders(for: targetURL, rootURL: rootURL)
        completionHandler(next)
    }

    func urlSession(_: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void)
    {
        let space = challenge.protectionSpace
        let origin = KSHTTPHeaderSanitizer.canonicalOrigin(for: rootURL)
        guard !space.isProxy(), origin?.scheme == "https", space.host.lowercased() == origin?.host,
              space.port == origin?.port else {
            completionHandler(.performDefaultHandling, nil)
            return
        }
        if space.authenticationMethod == NSURLAuthenticationMethodClientCertificate, let clientCredential {
            completionHandler(.useCredential, clientCredential)
        } else if space.authenticationMethod == NSURLAuthenticationMethodServerTrust, let trust = space.serverTrust {
            if options.skipsPlaylistTLSVerification {
                completionHandler(.useCredential, URLCredential(trust: trust))
            } else if let trustAnchors {
                let trusted = SecTrustSetAnchorCertificates(trust, trustAnchors as CFArray) == errSecSuccess
                    && SecTrustSetAnchorCertificatesOnly(trust, true) == errSecSuccess
                    && SecTrustEvaluateWithError(trust, nil)
                completionHandler(trusted ? .useCredential : .cancelAuthenticationChallenge,
                                  trusted ? URLCredential(trust: trust) : nil)
            } else {
                completionHandler(.performDefaultHandling, nil)
            }
        } else {
            completionHandler(.performDefaultHandling, nil)
        }
    }

    func urlSession(_: URLSession, task _: URLSessionTask, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void)
    {
        let space = challenge.protectionSpace
        if space.isProxy(), challenge.previousFailureCount == 0, let proxy, let user = proxy.user,
           space.host.lowercased() == proxy.host?.lowercased(), space.port == (proxy.port ?? 80) {
            completionHandler(.useCredential, URLCredential(user: user, password: proxy.password ?? "", persistence: .forSession))
        } else {
            completionHandler(.performDefaultHandling, nil)
        }
    }

    func urlSession(_: URLSession, dataTask _: URLSessionDataTask, didReceive response: URLResponse,
                    completionHandler: @escaping (URLSession.ResponseDisposition) -> Void)
    {
        guard let http = response as? HTTPURLResponse,
              (200 ..< 300).contains(http.statusCode),
              let finalURL = http.url,
              hlsAllowsPlaylistURL(finalURL, forRootURL: rootURL)
        else {
            lock.withLock { failed = true }
            completionHandler(.cancel)
            return
        }
        lock.withLock { resolvedURL = finalURL }
        completionHandler(.allow)
    }

    func urlSession(_: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        let shouldCancel = lock.withLock { () -> Bool in
            guard !failed, CACurrentMediaTime() < deadline, !item.isIOInterrupted(),
                  receivedData.count + data.count <= limit
            else {
                failed = true
                return true
            }
            receivedData.append(data)
            return false
        }
        if shouldCancel {
            dataTask.cancel()
        }
    }

    func urlSession(_: URLSession, task _: URLSessionTask, didCompleteWithError error: Error?) {
        if error != nil {
            lock.withLock { failed = true }
        }
        finished.signal()
    }
}

extension MEPlayerItem {
    /// Forwards one `io_open` to the original hook, then records the effective
    /// URL the protocol reported. Called by `hlsTrackedIOOpen` for every
    /// playlist and segment FFmpeg opens through the item's context.
    func openTrackedURL(_ s: UnsafeMutablePointer<AVFormatContext>,
                        _ pb: UnsafeMutablePointer<UnsafeMutablePointer<AVIOContext>?>?,
                        url: String, flags: Int32,
                        options: UnsafeMutablePointer<OpaquePointer?>?) -> Int32 {
        guard let open = savedIOOpen else { return AVError.invalidArgument.code }
        let result = open(s, pb, url, flags, options)
        guard result >= 0, let opened = pb?.pointee else { return result }
        var location: UnsafeMutablePointer<UInt8>?
        var resolved: String?
        if av_opt_get(opened, "location", AV_OPT_SEARCH_CHILDREN, &location) >= 0, let location {
            resolved = String(cString: UnsafeRawPointer(location).assumingMemoryBound(to: CChar.self))
            av_free(location)
        }
        hlsIOOpenTracker.append(requested: url, resolved: resolved)
        hlsIOOpenTracker.trackOpenContext(opened, requested: url, resolved: resolved)
        return result
    }

    func closeTrackedIO(_ s: UnsafeMutablePointer<AVFormatContext>,
                        _ pb: UnsafeMutablePointer<AVIOContext>?) -> Int32 {
        if let pb, let entry = hlsIOOpenTracker.takeOpenContext(pb),
           let manifest = hlsBufferedPlaylist(pb) {
            hlsIOOpenTracker.recordBufferedPlaylist(manifest, entry: entry, base: self.url)
        }
        if let close2 = savedIOClose2 {
            return close2(s, pb)
        }
        return pb.map { avio_close($0) } ?? 0
    }
}

/// Returns the playlist snapshot only when FFmpeg's buffer still holds the
/// whole playlist from offset zero.
private func hlsBufferedPlaylist(_ io: UnsafeMutablePointer<AVIOContext>?) -> String? {
    guard let io = io?.pointee, let buffer = io.buffer, let end = io.buf_end else { return nil }
    let count = buffer.distance(to: end)
    guard count >= 7, count <= io.buffer_size, io.pos == Int64(count) else { return nil }
    // Fast prefix check before UTF-8 decoding so binary segment closes are O(1)
    // with zero heap allocations.
    guard buffer[0] == 0x23, // '#'
          buffer[1] == 0x45, // 'E'
          buffer[2] == 0x58, // 'X'
          buffer[3] == 0x54, // 'T'
          buffer[4] == 0x4D, // 'M'
          buffer[5] == 0x33, // '3'
          buffer[6] == 0x55  // 'U'
    else { return nil }
    return String(decoding: UnsafeBufferPointer(start: buffer, count: count), as: UTF8.self)
}

private func hlsIsMasterPlaylist(_ manifest: String) -> Bool {
    manifest.contains("#EXT-X-STREAM-INF:")
}

private func hlsLooksLikePlaylist(_ url: URL) -> Bool {
    switch url.pathExtension.lowercased() {
    case "m3u8", "m3u": return true
    default: return false
    }
}

/// Enforces the root media URL's local/remote policy on any nested HLS playlist
/// URL: a local (`file://`) root may only open `file://` playlists, and a
/// remote root may only open `http://`/`https://` playlists.
func hlsAllowsPlaylistURL(_ candidate: URL, forRootURL rootURL: URL) -> Bool {
    guard let scheme = candidate.scheme?.lowercased() else { return false }
    if rootURL.isFileURL {
        return scheme == "file"
    }
    return scheme == "http" || scheme == "https"
}

/// Every variant URI in a master playlist that obeys `rootURL`'s local/remote
/// policy, resolved against the URL the master was actually served from.
func hlsMediaPlaylistURLs(inMaster manifest: String, relativeTo baseURL: URL, rootURL: URL) -> [URL] {
    var urls = [URL]()
    var sawStreamInfo = false
    for rawLine in manifest.split(whereSeparator: \.isNewline) {
        let line = String(rawLine).trimmingCharacters(in: .whitespaces)
        guard !line.isEmpty else { continue }
        if line.hasPrefix("#EXT-X-STREAM-INF:") {
            sawStreamInfo = true
            continue
        }
        guard sawStreamInfo, !line.hasPrefix("#") else { continue }
        sawStreamInfo = false
        guard let url = URL(string: line, relativeTo: baseURL)?.absoluteURL else { continue }
        if hlsAllowsPlaylistURL(url, forRootURL: rootURL) {
            urls.append(url)
        }
    }
    return urls
}

/// Parses a media playlist's segment and discontinuity schedule. A master
/// Playlists without segments (and masters) yield nil. Open (EVENT/live)
/// playlists keep the discontinuities already in the snapshot; only
/// `#EXT-X-ENDLIST` marks the schedule final.
func parseHLSMediaPlaylist(_ manifest: String) -> HLSPlaylistSchedule? {
    guard manifest.hasPrefix("#EXTM3U"), !hlsIsMasterPlaylist(manifest) else { return nil }
    var mediaSequence = 0
    var discontinuitySequence = 0
    var segments = [HLSPlaylistSchedule.Segment]()
    var boundaries = [HLSPlaylistSchedule.Boundary]()
    var elapsed = 0.0
    var pendingDuration: Double?
    var pendingBoundary: Int?
    var tagCount = 0
    var isComplete = false
    for rawLine in manifest.split(whereSeparator: \.isNewline) {
        let line = String(rawLine).trimmingCharacters(in: .whitespaces)
        guard !line.isEmpty else { continue }
        if line.hasPrefix("#EXT-X-MEDIA-SEQUENCE:") {
            mediaSequence = Int(line.dropFirst("#EXT-X-MEDIA-SEQUENCE:".count)) ?? mediaSequence
        } else if line.hasPrefix("#EXT-X-DISCONTINUITY-SEQUENCE:") {
            discontinuitySequence = Int(line.dropFirst("#EXT-X-DISCONTINUITY-SEQUENCE:".count)) ?? discontinuitySequence
        } else if line == "#EXT-X-DISCONTINUITY" {
            tagCount += 1
            pendingBoundary = saturatingAdd(discontinuitySequence, tagCount - 1)
        } else if line == "#EXT-X-ENDLIST" {
            isComplete = true
        } else if line.hasPrefix("#EXTINF:"),
                  let duration = Double(line.dropFirst("#EXTINF:".count).prefix { $0 != "," }),
                  duration.isFinite, duration > 0 {
            pendingDuration = duration
        } else if !line.hasPrefix("#"), let duration = pendingDuration {
            let index = segments.count
            // A hostile manifest can declare sequence numbers near `Int.max`;
            // FFmpeg parses them as int64 and never adds to them here. Swift's
            // `+` traps, which would crash the whole player process.
            let sequence = saturatingAdd(mediaSequence, index)
            segments.append(HLSPlaylistSchedule.Segment(mediaSequence: sequence,
                                                        start: elapsed, duration: duration))
            if let boundary = pendingBoundary {
                boundaries.append(HLSPlaylistSchedule.Boundary(mediaSequence: sequence,
                                                               discontinuitySequence: boundary,
                                                               position: elapsed))
            }
            pendingBoundary = nil
            elapsed += duration
            pendingDuration = nil
        }
    }
    guard !segments.isEmpty else { return nil }
    return HLSPlaylistSchedule(segments: segments, boundaries: boundaries, isComplete: isComplete)
}

/// `lhs + rhs` saturated to `Int`. Manifest-declared sequence numbers can sit
/// at `Int.max`, and wrapping or trapping there corrupts the schedule or kills
/// the process.
func saturatingAdd(_ lhs: Int, _ rhs: Int) -> Int {
    let (result, overflow) = lhs.addingReportingOverflow(rhs)
    guard overflow else { return result }
    return rhs >= 0 ? .max : .min
}

/// FFmpeg folds statuses such as 410 into AVERROR_HTTP_OTHER_4XX. Its HTTP
/// protocol reports the exact response synchronously to av_log on the demux
/// thread, so associate that status with this input operation only.
private final class DemuxHTTPStatus {
    private static let key = "KSPlayer.DemuxHTTPStatus"
    var code = 0
    var hasHLSDiscontinuity = false

    static var current: DemuxHTTPStatus? { Thread.current.threadDictionary[key] as? DemuxHTTPStatus }

    static func begin() -> DemuxHTTPStatus {
        let status = DemuxHTTPStatus()
        Thread.current.threadDictionary[key] = status
        return status
    }

    func end() {
        Thread.current.threadDictionary.removeObject(forKey: Self.key)
    }
}

private let videoClockDiscontinuityThreshold: TimeInterval = 5

// A host-clock anchor independent of renderer tick frequency and audio offsets.
struct VideoPlaybackClock {
    private var anchor: (media: TimeInterval, host: TimeInterval)?
    private var rate = 1.0
    private var running = false
    private(set) var lastVideoTime: TimeInterval?

    func time(at host: TimeInterval) -> TimeInterval? {
        anchor.map { $0.media + (running ? max(0, host - $0.host) * rate : 0) }
    }

    mutating func reset(to time: TimeInterval? = nil, at host: TimeInterval = CACurrentMediaTime()) {
        anchor = time.map { ($0, host) }
        lastVideoTime = time
    }

    mutating func noteFrame(_ time: TimeInterval, at host: TimeInterval) {
        guard time.isFinite else { return }
        lastVideoTime = time
        if anchor == nil {
            anchor = (time, host)
        }
    }

    mutating func setRate(_ rate: Double, at host: TimeInterval) {
        guard rate.isFinite, rate > 0, self.rate != rate else { return }
        anchor = time(at: host).map { ($0, host) }
        self.rate = rate
    }

    mutating func setRunning(_ running: Bool, at host: TimeInterval) {
        guard self.running != running else { return }
        anchor = time(at: host).map { ($0, host) }
        self.running = running
    }
}

// MARK: - Overflow-safe arithmetic helpers

/// Maps a non-finite `TimeInterval` to 0. Timestamps built from corrupt packets
/// reach `Double.infinity`/`nan`, and `nan - nan` silently poisons every later
/// comparison before it finally traps in an `Int64(_:)` conversion.
func safeSeconds(_ value: TimeInterval) -> TimeInterval {
    value.isFinite ? value : 0
}

func demuxSeekParameters(to seconds: Double, start: Double, clock: Double, byteSeek: (position: Int64, bitRate: Int64)?, allowPreroll: Bool = false) -> (min: Int64, target: Int64, max: Int64) {
    let absoluteTime = safeSeconds(seconds) + safeSeconds(start)
    let clock = safeSeconds(clock)
    let base: Int64
    let target: Int64
    if let byteSeek {
        base = max(0, byteSeek.position)
        let bytesPerSecond = byteSeek.bitRate > 0 ? Double(byteSeek.bitRate) / 8 : 180_000
        let offset = (absoluteTime - clock) * bytesPerSecond
        target = clampToInt64(min(Double(Int64.max), max(0, Double(base) + offset)))
    } else {
        let scale = Double(AV_TIME_BASE)
        base = clampToInt64(min(Double(Int64.max), max(Double(Int64.min), clock * scale)))
        target = clampToInt64(min(Double(Int64.max), max(Double(Int64.min), absoluteTime * scale)))
    }
    // A forward timestamp seek can need the same keyframe as the previous seek.
    let boundsStartAtPlayhead = byteSeek != nil || !allowPreroll
    let lower = boundsStartAtPlayhead && target > base ? min(target, addClamped(base, 2)) : Int64.min
    let upper = target < base ? max(target, addClamped(base, -2)) : Int64.max
    return (lower, target, upper)
}

/// Converts seconds to an `Int64` count of seconds, clamping instead of
/// trapping on non-finite or out-of-range input.
func clampToInt64(_ value: Double) -> Int64 {
    guard value.isFinite else { return 0 }
    let truncated = value.rounded(.towardZero)
    return Int64(exactly: truncated) ?? (truncated < 0 ? .min : .max)
}

/// `lhs * rhs` clamped to `Int64`, for seek offsets scaled by a bit rate.
func multiplyClamped(_ lhs: Int64, _ rhs: Int64) -> Int64 {
    let (result, overflow) = lhs.multipliedReportingOverflow(by: rhs)
    guard overflow else { return result }
    return (lhs < 0) == (rhs < 0) ? .max : .min
}

/// `lhs + rhs` clamped to `Int64`, for seek targets built from a file offset.
func addClamped(_ lhs: Int64, _ rhs: Int64) -> Int64 {
    let (result, overflow) = lhs.addingReportingOverflow(rhs)
    guard overflow else { return result }
    return rhs > 0 ? .max : .min
}

private final class CustomIOContext {
    private let source: AbstractAVIOContext
    let context: UnsafeMutablePointer<AVIOContext>

    init?(source: AbstractAVIOContext) {
        self.source = source
        guard source.bufferSize > 0, let buffer = av_malloc(Int(source.bufferSize)) else { return nil }
        let context = avio_alloc_context(buffer, source.bufferSize, source.writable ? 1 : 0, Unmanaged.passUnretained(source).toOpaque()) { opaque, buffer, size -> Int32 in
            let value = Unmanaged<AbstractAVIOContext>.fromOpaque(opaque!).takeUnretainedValue()
            let ret = value.read(buffer: buffer, size: size)
            return Int32(ret)
        } _: { opaque, buffer, size -> Int32 in
            let value = Unmanaged<AbstractAVIOContext>.fromOpaque(opaque!).takeUnretainedValue()
            let ret = value.write(buffer: buffer, size: size)
            return Int32(ret)
        } _: { opaque, offset, whence -> Int64 in
            let value = Unmanaged<AbstractAVIOContext>.fromOpaque(opaque!).takeUnretainedValue()
            if whence == AVSEEK_SIZE {
                return value.fileSize()
            }
            return value.seek(offset: offset, whence: whence)
        }
        guard let context else {
            av_free(buffer)
            return nil
        }
        self.context = context
    }

    deinit {
        // FFmpeg may have replaced the original IO buffer while probing.
        av_freep(&context.pointee.buffer)
        var pointer: UnsafeMutablePointer<AVIOContext>? = context
        avio_context_free(&pointer)
        source.close()
    }
}
