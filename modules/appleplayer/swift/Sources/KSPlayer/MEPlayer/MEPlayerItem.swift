//
//  MEPlayerItem.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//

import AVFoundation
import FFmpegKit
import Libavcodec
import Libavfilter
import Libavformat
import os

public final class MEPlayerItem: @unchecked Sendable {
    private let url: URL
    private let options: KSOptions
    private let operationQueue = OperationQueue()
    private let condition = NSCondition()
    private let bytesLock = NSLock()
    private let clocks = OSAllocatedUnfairLock(initialState: (
        video: KSClock(), audio: KSClock(), audioStalled: true, videoPlayback: VideoPlaybackClock()
    ))
    /// Leaf lock for flags read from FFmpeg's interrupt callback and the
    /// CoreAudio render thread, which must never block on `condition`.
    private let flags = OSAllocatedUnfairLock(initialState: (ioInterruptRequested: false, codecFinishPending: false))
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
    private var isFirst = true
    private var isSeek = false
    private var allPlayerItemTracks = [PlayerItemTrackProtocol]()
    private var maxFrameDuration = 10.0
    private var videoAudioTracks = [PlayerItemTrackProtocol]()
    private var videoTrack: SyncPlayerItemTrack<VideoVTBFrame>?
    var isHardwareDecoding: Bool { videoTrack?.isHardwareDecoding ?? false }
    private var audioTrack: SyncPlayerItemTrack<AudioFrame>?
    private var selectionGeneration: UInt64 = 0 // guarded by condition
    private var _assetTracks = [FFmpegAssetTrack]()
    var assetTracks: [FFmpegAssetTrack] { condition.withLock { _assetTracks } }
    private var assetTrackMap = [Int32: FFmpegAssetTrack]()
    private var videoAdaptation: VideoAdaptationState?
    private var videoDisplayCount = 0
    private var seekByBytes = false
    private var lastVideoDisplayTime = CACurrentMediaTime()
    public private(set) var chapters: [Chapter] = []
    public var currentPlaybackTime: TimeInterval {
        condition.withLock { (mainClock().time - startTime).seconds }
    }

    private var seekTime = TimeInterval(0)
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
            flags.withLock { $0.ioInterruptRequested = interrupt }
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
            guard isFilterLog || httpStatus != nil || level <= KSOptions.logLevel.rawValue else {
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
        for candidate in tracks where candidate.mediaType == track.mediaType {
            candidate.isEnabled = (candidate === track)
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
            audioTrack?.flushDecodedFrames()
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

    /// Snapshot of the track list; it is replaced on the open thread while the
    /// main thread (seek/shutdown) and the close thread iterate it.
    private func tracksSnapshot() -> [PlayerItemTrackProtocol] {
        condition.lock()
        defer { condition.unlock() }
        return allPlayerItemTracks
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

    private func readClocks() -> (video: KSClock, audio: KSClock) {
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
        clocks.withLock { $0.videoPlayback.setRate(Double(rate), at: CACurrentMediaTime()) }
    }

    func setVideoPlaybackRunning(_ running: Bool) {
        clocks.withLock { $0.videoPlayback.setRunning(running, at: CACurrentMediaTime()) }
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
        avformat_close_input(&formatCtx)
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
        let previousTracks = condition.withLock { () -> [PlayerItemTrackProtocol] in
            let previousTracks = allPlayerItemTracks
            allPlayerItemTracks = []
            isFirst = true
            isSeek = false
            return previousTracks
        }
        previousTracks.forEach { $0.shutdown() }
        assetTracks.forEach { $0.detachStream() }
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
        var avOptions = options.inputFormatOptions(for: url).avOptions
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
        if result == AVError.eof.code, httpStatus.code == 0 {
            closeInput()
            condition.lock()
            let wasClosed = (state == .closed)
            if !wasClosed {
                state = .finished
            }
            condition.unlock()
            if !wasClosed {
                delegate?.sourceDidFinished(self)
            }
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
        if let probesize = options.probesize {
            formatCtx.pointee.probesize = probesize
        }
        if let maxAnalyzeDuration = options.maxAnalyzeDuration {
            formatCtx.pointee.max_analyze_duration = maxAnalyzeDuration
        }
        httpStatus.code = 0
        result = avformat_find_stream_info(formatCtx, nil)
        updateBytesRead()
        guard !isClosed() else {
            closeInput()
            return
        }
        guard result == 0 else {
            fail(.init(errorCode: .formatFindStreamInfo, avErrorCode: result, httpStatus: httpStatus.code))
            closeInput()
            return
        }
        // FIXME: hack, ffplay maybe should not use avio_feof() to test for the end
        formatCtx.pointee.pb?.pointee.eof_reached = 0
        let isSeekable = formatCtx.pointee.pb.map { $0.pointee.seekable > 0 } ?? true
        condition.lock()
        cachedSeekable = isSeekable
        condition.unlock()
        let flags = formatCtx.pointee.iformat.pointee.flags
        maxFrameDuration = flags & AVFMT_TS_DISCONT == AVFMT_TS_DISCONT ? 10.0 : 3600.0
        options.findTime = CACurrentMediaTime()
        options.formatName = String(cString: formatCtx.pointee.iformat.pointee.name)
        seekByBytes = (flags & AVFMT_NO_BYTE_SEEK == 0) && (flags & AVFMT_TS_DISCONT != 0) && options.formatName != "ogg"
        if formatCtx.pointee.start_time != Int64.min {
            condition.withLock {
                startTime = CMTime(value: formatCtx.pointee.start_time, timescale: AV_TIME_BASE)
                updateClocks(videoTime: startTime, audioTime: startTime)
            }
        }
        duration = TimeInterval(max(formatCtx.pointee.duration, 0)) / TimeInterval(AV_TIME_BASE)
        options.isLiveStream = (duration == 0)
        fileSize = Double(formatCtx.pointee.bit_rate) * duration / 8
        createCodec(formatCtx: formatCtx)
        // Snapshot the container metadata while still on the open thread, so
        // DynamicInfo never has to dereference formatCtx.
        refreshMetadataSnapshot()
        if formatCtx.pointee.nb_chapters > 0 {
            chapters.removeAll()
            for i in 0 ..< formatCtx.pointee.nb_chapters {
                if let chapter = formatCtx.pointee.chapters[Int(i)]?.pointee {
                    let timeBase = Timebase(chapter.time_base)
                    let start = timeBase.cmtime(for: chapter.start).seconds
                    let end = timeBase.cmtime(for: chapter.end).seconds
                    let metadata = toDictionary(chapter.metadata)
                    let title = metadata["title"] ?? ""
                    chapters.append(Chapter(start: start, end: end, title: title))
                }
            }
        }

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
        videoTrack = nil
        audioTrack = nil
        videoAudioTracks.removeAll()
        var bestAudioForVideo = [Int32: Int32]()
        let assetTracks: [FFmpegAssetTrack] = (0 ..< Int(formatCtx.pointee.nb_streams)).compactMap { i in
            if let coreStream = formatCtx.pointee.streams[i] {
                coreStream.pointee.discard = AVDISCARD_ALL
                if let assetTrack = FFmpegAssetTrack(stream: coreStream, containerStartTime: startTime, selectionChanged: { [weak self] in
                    guard let self else { return }
                    self.condition.withLock { self.selectionGeneration &+= 1 }
                }) {
                    if assetTrack.mediaType == .subtitle {
                        let subtitle = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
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
            if let first = videos.first(where: { $0.trackID == videoIndex }) {
                first.isEnabled = true
                let rotation = first.rotation
                if rotation > 0, options.autoRotate {
                    options.hardwareDecode = false
                    if abs(rotation - 90) <= 1 {
                        options.videoFilters.append("transpose=clock")
                    } else if abs(rotation - 180) <= 1 {
                        options.videoFilters.append("hflip")
                        options.videoFilters.append("vflip")
                    } else if abs(rotation - 270) <= 1 {
                        options.videoFilters.append("transpose=cclock")
                    } else if abs(rotation) > 1 {
                        options.videoFilters.append("rotate=\(rotation)*PI/180")
                    }
                }
                naturalSize = abs(rotation - 90) <= 1 || abs(rotation - 270) <= 1 ? first.naturalSize.reverse : first.naturalSize
                options.process(assetTrack: first)
                let frameCapacity = options.videoFrameMaxCount(fps: first.nominalFrameRate, naturalSize: naturalSize, isLive: duration == 0)
                let track = options.syncDecodeVideo ? SyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: frameCapacity, options: options) : AsyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: frameCapacity, options: options)
                track.delegate = self
                newPlayerItemTracks.append(track)
                videoTrack = track
                if !first.isAttachedPicture {
                    videoAudioTracks.append(track)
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
            track.delegate = self
            newPlayerItemTracks.append(track)
            audioTrack = track
            videoAudioTracks.append(track)
            setAudioStalled(false)
        } else if let videoTrack, videoAudioTracks.isEmpty {
            videoAudioTracks.append(videoTrack)
        }
        condition.lock()
        _assetTracks = assetTracks
        self.bestAudioForVideo = bestAudioForVideo
        allPlayerItemTracks = newPlayerItemTracks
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
        defer { httpStatus.end() }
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
            let requestID = seekRequestID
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
                let (seekMin, timeStamp, seekMax) = demuxSeekParameters(to: seekToTime, start: startTime.seconds, clock: clockTime, byteSeek: byteSeek)
                // can not seek to key frame
                let seekStartTime = CACurrentMediaTime()
                var result = avformat_seek_file(formatCtx, -1, seekMin, timeStamp, seekMax, seekFlags)
//                var result = av_seek_frame(formatCtx, -1, timeStamp, seekFlags)
                // When seeking before the beginning of the file, and seeking fails,
                // try again without the backwards flag to make it seek to the
                // beginning.
                if result < 0, seekFlags & AVSEEK_FLAG_BACKWARD == AVSEEK_FLAG_BACKWARD {
                    KSLog("seek to \(seekToTime) failed. seekFlags remove BACKWARD")
                    options.seekFlags &= ~AVSEEK_FLAG_BACKWARD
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
                    isSeek = true
                    tracksSnapshot().forEach { $0.seek(time: soughtTime.seconds) }
                }
                condition.lock()
                let becameReading = state == .seeking && requestID == seekRequestID
                let completionHandler = becameReading ? seekingCompletionHandler : nil
                if becameReading {
                    seekingCompletionHandler = nil
                    if succeeded {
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

    private func seekToInitialPlaybackTime() {
        let startPlayTime = options.startPlayTime
        guard startPlayTime.isFinite, startPlayTime > 0 else { return }
        let timestamp = startTime + CMTime(seconds: startPlayTime)
        guard timestamp.seconds.isFinite else { return }

        let byteSeek: (position: Int64, bitRate: Int64)? = seekByBytes
            ? (formatCtx?.pointee.pb.map(avio_tell) ?? 0, formatCtx?.pointee.bit_rate ?? 0)
            : nil
        let (seekMin, target, seekMax) = demuxSeekParameters(
            to: startPlayTime, start: startTime.seconds, clock: startTime.seconds, byteSeek: byteSeek
        )
        let seekFlags = seekByBytes ? AVSEEK_FLAG_BYTE : 0
        let seekStartTime = CACurrentMediaTime()
        let result = avformat_seek_file(formatCtx, -1, seekMin, target, seekMax, seekFlags)
        if result >= 0 {
            updateClocks(videoTime: timestamp, audioTime: timestamp)
        }
        KSLog("start PlayTime: \(timestamp.seconds) spend Time: \(CACurrentMediaTime() - seekStartTime) result: \(result)")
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
        let readStillCurrent = condition.withLock { state == .reading || state == .paused }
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
                let tracks = tracksSnapshot()
                // Only the queued (async) tracks can pre-buffer the next
                // cycle while the current one renders. A synchronous track
                // (e.g. an embedded subtitle track, or video/audio when
                // `syncDecodeVideo`/`syncDecodeAudio` is on) would decode the
                // next cycle's packets into the current cycle's render queue
                // and corrupt it, or stall waiting for render space. Those
                // fall back to the EOF + seek-to-start loop below.
                if options.isLoopPlay,
                   videoAudioTracks.allSatisfy(\.supportsSeamlessLoop),
                   tracks.allSatisfy({ !$0.isLoopModel })
                {
                    guard condition.withLock({ state == .reading || state == .paused }) else { return true }
                    tracks.forEach { $0.isLoopModel = true }
                    _ = av_seek_frame(formatCtx, -1, startTime.value, AVSEEK_FLAG_BACKWARD)
                } else {
                    condition.lock()
                    guard state == .reading || state == .paused else {
                        condition.unlock()
                        return true
                    }
                    // Publish EOF on every track before a synchronous decoder
                    // can block on a full render queue. A seek can still wake it.
                    state = .finished
                    tracks.forEach { $0.signalEndOfFile() }
                    condition.unlock()
                    tracks.forEach { $0.finishSynchronousDecoding() }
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
        let isLiveIOError = (options.isLiveStream || !cachedSeekable)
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
        let pendingSeek = seekingCompletionHandler
        seekingCompletionHandler = nil
        condition.broadcast()
        condition.unlock()
        if let pendingSeek {
            DispatchQueue.main.async {
                pendingSeek(false)
            }
        }
        invalidateCapacityTimer()
        // 故意循环引用。等结束了。才释放
        let closeOperation = BlockOperation {
            Thread.current.name = (self.operationQueue.name ?? "") + "_close"
            self.tracksSnapshot().forEach { $0.shutdown() }
            KSLog("清空formatCtx")
            self.updateBytesRead()
            self.formatCtx?.pointee.interrupt_callback.opaque = nil
            self.formatCtx?.pointee.interrupt_callback.callback = nil
            // Drop every AVStream pointer *before* the context is freed: a
            // main-thread isEnabled read or a late select(track:) would
            // otherwise dereference freed memory.
            self.assetTracks.forEach { track in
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
            tracks.forEach { $0.shutdown() }
        }
    }

    func stopRecord() {
        recorderLock.withLock { closeOutputFormatContextLocked(writeTrailer: true) }
    }

    public func seek(time: TimeInterval, completion: @escaping ((Bool) -> Void)) {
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
            seekRequestID &+= 1
        }
        let tracks = allPlayerItemTracks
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
        if shouldFlushTracks {
            // Unblock a producer waiting on a full queue. The accurate seek
            // target is applied after the demuxer confirms the seek.
            tracks.forEach { $0.seek(time: 0) }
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
        guard let capacitys = bufferingCapacities() else { return }
        var loadingState = options.playable(capacitys: capacitys, isFirst: isFirst, isSeek: isSeek)
        if isFirst, loadingState.isPlayable, options.isLiveStream {
            alignLiveTracksForStart()
            // Trimming may have emptied a queue: only start when still playable.
            loadingState = options.playable(capacitys: capacitys, isFirst: isFirst, isSeek: isSeek)
        }
        delegate?.sourceDidChange(self, loadingState: loadingState)
        if loadingState.isPlayable {
            isFirst = false
            isSeek = false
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
            if let since = liveAudioSilentSince {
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
            let alignedA = audioTrack?.outputRenderQueue.peek()?.cmtime ?? alignedV.cmtime
            updateClocks(videoTime: alignedV.cmtime, audioTime: alignedA)
        }
    }

    func codecDidFinished(track: some CapacityProtocol) {
        // Called from render threads (including the CoreAudio RT thread):
        // never run the bookkeeping, delegate calls or seek there. Coalesce to
        // one pending main-thread pass.
        let isAudio = track.mediaType == .audio
        let alreadyPending = flags.withLock {
            let pending = $0.codecFinishPending
            $0.codecFinishPending = true
            return pending
        }
        if isAudio {
            // Leaf lock store; the clock switch must not wait for main.
            setAudioStalled(true)
        }
        guard !alreadyPending else { return }
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            self.flags.withLock { $0.codecFinishPending = false }
            self.handleCodecDidFinished()
        }
    }

    private func handleCodecDidFinished() {
        guard videoAudioTracks.allSatisfy(\.isDrained) else { return }
        if let error = requiredDecoderError {
            fail(error, duringRead: true)
            return
        }
        delegate?.sourceDidFinished(self)
        guard options.isLoopPlay else {
            setTimerFireDate(.distantFuture)
            return
        }

        setAudioStalled(audioTrack == nil)
        clocks.withLock { $0.videoPlayback.reset() }
        tracksSnapshot().forEach { $0.isLoopModel = false }
        let sourceState = condition.withLock { state }
        switch sourceState {
        case .finished:
            setTimerFireDate(.distantFuture)
            seek(time: 0) { _ in }
        case .reading, .paused:
            resume()
            setTimerFireDate(.distantPast)
        default:
            break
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
        assetTracks.first { $0.mediaType == .video && $0.isEnabled }?.isEnabled = false
        newFFmpegAssetTrack.isEnabled = true
        findBestAudio(videoTrack: newFFmpegAssetTrack)
        let bitRateState = VideoAdaptationState.BitRateState(bitRate: newBitrate, time: CACurrentMediaTime())
        videoAdaptation?.bitRateStates.append(bitRateState)
        delegate?.sourceDidChange(oldBitRate: oldBitRate, newBitrate: newBitrate)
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
            (dynamicInfo.audioVideoSyncDiff, type) = options.videoClockSync(main: audioClock, nextVideoTime: frame.seconds, fps: Double(frame.fps), frameCount: count)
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
            videoTrack.seekTime = mainClock().time.seconds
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
        let headTime = track.outputRenderQueue.peek()?.seconds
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
                let time = frame.seconds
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
        if let frame = audioTrack?.getOutputRender() {
            SubtitleModel.audioRecognizes.first {
                $0.isEnabled
            }?.append(frame: frame)
            return frame
        } else {
            return nil
        }
    }
}

/// FFmpeg folds statuses such as 410 into AVERROR_HTTP_OTHER_4XX. Its HTTP
/// protocol reports the exact response synchronously to av_log on the demux
/// thread, so associate that status with this input operation only.
private final class DemuxHTTPStatus {
    private static let key = "KSPlayer.DemuxHTTPStatus"
    var code = 0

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

func demuxSeekParameters(to seconds: Double, start: Double, clock: Double, byteSeek: (position: Int64, bitRate: Int64)?) -> (min: Int64, target: Int64, max: Int64) {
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
    let lower = target > base ? min(target, addClamped(base, 2)) : Int64.min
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
