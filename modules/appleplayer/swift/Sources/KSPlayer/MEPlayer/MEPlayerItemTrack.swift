//
//  Decoder.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//
import AVFoundation
import CoreMedia
import Libavformat

protocol PlayerItemTrackProtocol: CapacityProtocol, AnyObject {
    init(mediaType: AVFoundation.AVMediaType, frameCapacity: UInt8, options: KSOptions)
    // 是否无缝循环
    var isLoopModel: Bool { get set }
    /// Whether this track can hold the next loop cycle's packets while the
    /// current cycle's frames still render. Only the queued (async) tracks
    /// can; a synchronous track decodes straight into the shared render queue,
    /// so a next-cycle packet would jump ahead of the current cycle's frames.
    var supportsSeamlessLoop: Bool { get }
    var isEndOfFile: Bool { get set }
    var isDrained: Bool { get }
    var delegate: CodecCapacityDelegate? { get set }
    func decode()
    func seek(time: TimeInterval)
    func flushDecodedFrames(seekTarget: TimeInterval, onPresentationTimeline: Bool, timelineEpoch: UInt64?)
    func putPacket(packet: Packet)
    func signalEndOfFile()
    func finishSynchronousDecoding()
//    func getOutputRender<Frame: ObjectQueueItem>(where predicate: ((Frame) -> Bool)?) -> Frame?
    func shutdown()
}

extension PlayerItemTrackProtocol {
    func flushDecodedFrames(seekTarget: TimeInterval, onPresentationTimeline: Bool) {
        flushDecodedFrames(seekTarget: seekTarget, onPresentationTimeline: onPresentationTimeline, timelineEpoch: nil)
    }
}

private enum PacketDisposition {
    case decode
    case buffer
    case drop
}

/// O(1) amortized FIFO deque using a head index. Releases popped elements
/// immediately so class-backed packets do not retain native FFmpeg buffers, and
/// compacts backing storage only when `head >= 64 && head * 2 >= storage.count`.
struct HeadIndexDeque<Element> {
    private var storage = ContiguousArray<Element?>()
    private var head = 0

    var count: Int { storage.count - head }
    var isEmpty: Bool { head >= storage.count }

    mutating func append(_ element: Element) {
        storage.append(element)
    }

    @discardableResult
    mutating func popFirst() -> Element? {
        guard head < storage.count else { return nil }
        let element = storage[head]
        storage[head] = nil
        head += 1
        if head == storage.count {
            storage.removeAll(keepingCapacity: true)
            head = 0
        } else if head >= 64, head * 2 >= storage.count {
            storage.removeFirst(head)
            head = 0
        }
        return element
    }

    mutating func removeAll(keepingCapacity: Bool = false) {
        storage.removeAll(keepingCapacity: keepingCapacity)
        head = 0
    }

    mutating func drainAll() -> [Element] {
        guard head < storage.count else {
            head = 0
            return []
        }
        var result = [Element]()
        result.reserveCapacity(count)
        for index in head ..< storage.count {
            if let element = storage[index] {
                result.append(element)
            }
        }
        storage.removeAll(keepingCapacity: false)
        head = 0
        return result
    }

    func forEachElement(_ body: (Element) -> Void) {
        guard head < storage.count else { return }
        for index in head ..< storage.count {
            if let element = storage[index] {
                body(element)
            }
        }
    }

    func contains(where predicate: (Element) -> Bool) -> Bool {
        guard head < storage.count else { return false }
        for index in head ..< storage.count {
            if let element = storage[index], predicate(element) {
                return true
            }
        }
        return false
    }
}

class SyncPlayerItemTrack<Frame: MEFrame>: PlayerItemTrackProtocol, CustomStringConvertible {
    fileprivate var _seekTime = 0.0
    private var seekOnPresentationTimeline = false
    var seekTime: TimeInterval {
        get { stateLock.withLock { _seekTime } }
        set {
            stateLock.withLock {
                _seekTime = newValue
            seekOnPresentationTimeline = false
                resetVideoSeekPreview()
            }
        }
    }
    // Keep the latest preroll frame for an EOF preview if no frame reaches
    // the seek target. It never enters the playback queue. Guarded by stateLock.
    private var lastVideoFrameBeforeSeek: VideoVTBFrame?
    private var hasVideoFrameAtOrAfterSeek = false
    private var lastPacketDecodeTime: TimeInterval?
    // Advances under decoderLock once delayed output in the old segment
    // has drained. Packet callbacks capture their segment at submission.
    private var segmentEpoch: UInt64 = 0
    private var presentationOffset = CMTime.zero
    // Set before publishing the track. These demuxers can restart DTS at a
    // segment boundary without restarting the track.
    var timestampsMayDiscontinue = false
    var eofVideoPreviewFrame: VideoVTBFrame? {
        stateLock.withLock { _isEndOfFile && _state == .finished ? lastVideoFrameBeforeSeek : nil }
    }

    fileprivate func resetVideoSeekPreview() {
        lastVideoFrameBeforeSeek = nil
        hasVideoFrameAtOrAfterSeek = false
        lastPacketDecodeTime = nil
    }

    func discardVideoPreviewFrame(_ frame: VideoVTBFrame) {
        stateLock.withLock {
            if lastVideoFrameBeforeSeek === frame {
                lastVideoFrameBeforeSeek = nil
            }
        }
        outputRenderQueue.removeAll { ($0 as? VideoVTBFrame) === frame }
    }
    fileprivate let options: KSOptions
    fileprivate let decoderLock = NSRecursiveLock()
    /// Per-stream decoders. Internal rather than private so a test can install
    /// a spy decoder and observe the codec flush a seek schedules.
    var decoderMap = [Int32: DecodeProtocol]()
    /// Guards track state and queue references. The decoder callbacks (VideoToolbox
    /// threads) read `state` while the decode thread may hold `decoderLock`
    /// around a session rebuild/invalidate, so scalar reads must not wait on
    /// `decoderLock`. Compound transitions take `decoderLock` and then this
    /// lock. Queue operations run outside this lock.
    fileprivate let stateLock = NSLock()
    fileprivate var _state = MECodecState.idle
    fileprivate var _isEndOfFile = false
    private var _isHardwareDecoding = false
    var isHardwareDecoding: Bool { stateLock.withLock { _isHardwareDecoding } }

    // MARK: VideoToolbox mid-stream recovery state

    /// Set once this track gave up on VideoToolbox. It only ever affects this
    /// track's own decode path: `options` is shared by every track of the item
    /// and by later playbacks, so flipping `options.hardwareDecode` here would
    /// force *all* of them to software for the rest of the session.
    /// Written with `decoderLock` held, read when a decoder is (re)built.
    private var forceSoftwareDecode = false
    /// How many consecutive VideoToolbox decoder failures the track has seen.
    /// Guarded by `stateLock` because VideoToolbox callbacks can reset it.
    private var vtConsecutiveFailures = 0
    /// Frames delivered by VideoToolbox since the last failure. A stable stretch
    /// of hardware playback makes the next hiccup a "first" failure again.
    /// Guarded by `stateLock`, like `vtConsecutiveFailures`.
    private var vtFramesSinceRecovery = 0

    fileprivate var state: MECodecState {
        get {
            stateLock.lock()
            defer { stateLock.unlock() }
            return _state
        }
        set {
            stateLock.lock()
            _state = newValue
            if newValue == .finished {
                if mediaType != .video { _seekTime = 0 }
                latestSubtitleStart = nil
            }
            stateLock.unlock()
        }
    }

    /// Atomically moves to `newState` unless the track is in one of `blocked`
    /// (by default `.closed`, so a late decode()/seek() can never resurrect a
    /// shut-down track). Returns whether the transition happened.
    @discardableResult
    fileprivate func transition(to newState: MECodecState, unlessIn blocked: [MECodecState] = [.closed]) -> Bool {
        stateLock.lock()
        guard !blocked.contains(_state) else {
            stateLock.unlock()
            return false
        }
        _state = newState
        if newState == .finished {
            if mediaType != .video { _seekTime = 0 }
            latestSubtitleStart = nil
        }
        stateLock.unlock()
        return true
    }

    /// Atomically moves `expected` -> `newState`; no-op from any other state.
    @discardableResult
    fileprivate func transition(from expected: MECodecState, to newState: MECodecState) -> Bool {
        stateLock.lock()
        defer { stateLock.unlock() }
        guard _state == expected else { return false }
        _state = newState
        return true
    }

    /// The decoder hit an unrecoverable error (e.g. unsupported audio codec).
    private var failure: NSError?
    var decodeError: NSError? { stateLock.withLock { _state == .failed ? failure : nil } }

    fileprivate func failDecoding(_ error: Error) {
        stateLock.withLock {
            guard _state == .decoding else { return }
            failure = error as NSError
            _state = .failed
        }
    }

    var isDrained: Bool {
        let eofState = stateLock.withLock { _isEndOfFile ? _state : nil }
        return eofState == .failed || (eofState == .finished && frameCount == 0)
    }

    var isEndOfFile: Bool {
        get {
            stateLock.lock()
            defer { stateLock.unlock() }
            return _isEndOfFile
        }
        set {
            if newValue {
                signalEndOfFile()
                finishSynchronousDecoding()
            } else {
                stateLock.withLock { _isEndOfFile = false }
            }
        }
    }

    func signalEndOfFile() {
        stateLock.withLock { _isEndOfFile = true }
    }

    func finishSynchronousDecoding() {
        drainDecoders { self.stateLock.withLock { self._state == .decoding && self._isEndOfFile } }
        stateLock.withLock {
            if _isEndOfFile, _state == .decoding || _state == .flush {
                _state = .finished
                if mediaType != .video { _seekTime = 0 }
                latestSubtitleStart = nil
            }
        }
    }

    var packetCount: Int { 0 }
    var packetMaxCount: Int { 0 }
    let description: String
    weak var delegate: CodecCapacityDelegate?
    let mediaType: AVFoundation.AVMediaType
    let outputRenderQueue: CircularBuffer<Frame>
    fileprivate var _isLoopModel = false
    /// Next loop cycle's packets, held while the current cycle's frames still
    /// render. Sync decoding cannot swap packet queues the way
    /// `AsyncPlayerItemTrack` does: decoding a next-cycle packet immediately
    /// would interleave (and, because the render queue is time-sorted, put
    /// ahead of) the current cycle's remaining frames. Guarded by `stateLock`.
    private var loopPackets = HeadIndexDeque<Packet>()
    /// Bumped by every seek flush, shutdown and new loop cycle. A handoff
    /// batch snapshots this and drops any of its packets that would otherwise
    /// be decoded (or published) into a timeline that has already moved on.
    /// Guarded by `stateLock`.
    private var loopPacketsGeneration: UInt64 = 0
    /// Minimum accepted `Packet.timelineEpoch`. Advanced by seeks and seamless
    /// loop cycle transitions so stale in-flight packets (such as CEA-608
    /// captions emitted from an old video decode after a seek flush) are
    /// dropped before they can consume `.flush` or seed the flushed decoder.
    /// Guarded by `stateLock`.
    fileprivate var _timelineEpoch: UInt64 = 0
    var currentTimelineEpoch: UInt64 { stateLock.withLock { _timelineEpoch } }

    func setMinimumTimelineEpoch(_ epoch: UInt64) {
        stateLock.withLock {
            if epoch > _timelineEpoch {
                _timelineEpoch = epoch
            }
        }
    }
    /// Cue-relative start of the newest subtitle cue observed in the current
    /// seek/loop epoch. An open-ended cue that arrives out of order after a
    /// newer cue already superseded it must not be revived: the newer cue may
    /// itself be expired and dropped by the accurate-seek filter, leaving
    /// nothing queued to retire the stale cue. Guarded by `stateLock`; reset
    /// by every seek flush, loop cycle, shutdown and finish.
    fileprivate var latestSubtitleStart: TimeInterval?
    /// Test seam: called on the decoding thread before each buffered
    /// next-cycle packet is decoded, so a test can interleave a seek with the
    /// handoff.
    var loopHandoffWillDecode: ((Int) -> Void)?
    /// Test seam: called after the handoff's generation check and before the
    /// `.flush` -> `.decoding` transition, so a test can interleave a seek
    /// exactly in that window.
    var loopHandoffWillTransition: (() -> Void)?
    var isLoopModel: Bool {
        get { stateLock.withLock { _isLoopModel } }
        set {
            // Same lock order as every other decoder access: `decoderLock`
            // first, then `stateLock`.
            decoderLock.lock()
            stateLock.lock()
            guard _state != .closed, _isLoopModel != newValue else {
                stateLock.unlock()
                decoderLock.unlock()
                return
            }
            _isLoopModel = newValue
            // Both edges of a loop cycle start a new subtitle epoch.
            latestSubtitleStart = nil
            if newValue {
                // A fresh cycle: nothing buffered for it yet, and any batch
                // still draining from the previous handoff is now stale.
                loopPacketsGeneration &+= 1
                loopPackets.removeAll()
                stateLock.unlock()
                decoderLock.unlock()
                return
            }
            _seekTime = 0
            resetVideoSeekPreview()
            let bufferedPackets = loopPackets.drainAll()
            let batchGeneration = loopPacketsGeneration
            let shouldDecode = _state == .decoding || _state == .flush
            stateLock.unlock()
            // The current cycle is over: its remaining frames must not render
            // next to the next cycle's first frames (their timestamps restart).
            // A seek that landed between the snapshot and now owns the queue,
            // so never flush it out from under the new timeline.
            guard loopBatchIsCurrent(batchGeneration) else {
                decoderLock.unlock()
                return
            }
            outputRenderQueue.flush()
            if shouldDecode {
                decoderMap.values.forEach { $0.doFlushCodec() }
                guard loopBatchIsCurrent(batchGeneration) else {
                    decoderLock.unlock()
                    return
                }
                // A seek may bump `loopPacketsGeneration` and set `.flush`
                // between the check above and this transition. Verify the
                // generation and move `.flush` -> `.decoding` in one
                // `stateLock` critical section: a superseded handoff must
                // abort without touching `state`, or it consumes the newer
                // seek's `.flush` and that seek's next packet skips the codec
                // flush.
                loopHandoffWillTransition?()
                let resumed = stateLock.withLock { () -> Bool in
                    guard _state != .closed, _state != .failed,
                          loopPacketsGeneration == batchGeneration else { return false }
                    if _state == .flush {
                        _state = .decoding
                    }
                    return _state == .decoding
                }
                guard resumed else {
                    decoderLock.unlock()
                    return
                }
                // Decode the buffered next-cycle packets in order. New packets
                // from the demuxer wait on `decoderLock`, so ordering holds.
                for (index, packet) in bufferedPackets.enumerated() {
                    guard loopBatchIsCurrent(batchGeneration), state == .decoding else { break }
                    loopHandoffWillDecode?(index)
                    // The handoff may have been superseded while the test seam
                    // or another thread held this batch; re-check before the
                    // packet reaches the render queue.
                    guard loopBatchIsCurrent(batchGeneration), state == .decoding else { break }
                    doDecode(packet: packet, loopBatchGeneration: batchGeneration)
                }
            }
            decoderLock.unlock()
        }
    }

    /// Whether a loop-handoff batch may still decode and publish frames.
    private func loopBatchIsCurrent(_ generation: UInt64?) -> Bool {
        guard let generation else { return true }
        return stateLock.withLock {
            _state != .closed && _state != .failed && loopPacketsGeneration == generation
        }
    }
    var supportsSeamlessLoop: Bool { false }
    var frameCount: Int { outputRenderQueue.count }
    var frameMaxCount: Int {
        outputRenderQueue.maxCount
    }

    var fps: Float {
        outputRenderQueue.fps
    }

    required init(mediaType: AVFoundation.AVMediaType, frameCapacity: UInt8, options: KSOptions) {
        self.options = options
        self.mediaType = mediaType
        description = mediaType.rawValue
        // 默认缓存队列大小跟帧率挂钩,经测试除以4，最优
        if mediaType == .audio {
            outputRenderQueue = CircularBuffer(initialCapacity: Int(frameCapacity), expanding: false)
        } else if mediaType == .video {
            outputRenderQueue = CircularBuffer(initialCapacity: Int(frameCapacity), sorted: true, expanding: false)
        } else {
            // Image cues can arrive out of order. Subtitle consumers are optional,
            // so discard the oldest cue at capacity without stalling decoding.
            outputRenderQueue = CircularBuffer(initialCapacity: Int(frameCapacity), sorted: true, maxCapacity: 256, dropOldestWhenFull: true)
        }
    }

    func decode() {
        isEndOfFile = false
        transition(to: .decoding)
    }

    func seek(time: TimeInterval) {
        flushDecodedFrames(seekTarget: options.isAccurateSeek ? time : 0, onPresentationTimeline: false, timelineEpoch: nil)
    }

    func flushDecodedFrames(seekTarget: TimeInterval = 0, onPresentationTimeline: Bool = false, timelineEpoch: UInt64? = nil) {
        stateLock.lock()
        guard _state != .closed else {
            stateLock.unlock()
            return
        }
        _seekTime = seekTarget
        seekOnPresentationTimeline = onPresentationTimeline
        resetVideoSeekPreview()
        _isEndOfFile = false
        _isLoopModel = false
        // A seek replaces the timeline: next-cycle packets buffered for the
        // old loop are meaningless now, and any handoff still draining them
        // must stop. The subtitle watermark belongs to the old epoch too.
        loopPackets.removeAll()
        loopPacketsGeneration &+= 1
        if let timelineEpoch {
            if timelineEpoch > _timelineEpoch {
                _timelineEpoch = timelineEpoch
            }
        } else {
            _timelineEpoch &+= 1
        }
        latestSubtitleStart = nil
        _state = .flush
        stateLock.unlock()
        outputRenderQueue.flush()
    }

    func putPacket(packet: Packet) {
        let disposition: PacketDisposition = stateLock.withLock {
            guard _state != .closed, _state != .failed else { return .drop }
            if let packetEpoch = packet.timelineEpoch, packetEpoch < _timelineEpoch {
                return .drop
            }
            guard _isLoopModel else { return .decode }
            // Buffer the next cycle's packets instead of decoding them into
            // the current cycle's render queue. Same hard ceiling idea as the
            // async track's packet queue: drop the oldest rather than grow
            // without bound while nothing renders.
            let limit = max(256, outputRenderQueue.maxCount)
            if loopPackets.count >= limit {
                loopPackets.popFirst()
            }
            loopPackets.append(packet)
            return .buffer
        }
        guard disposition == .decode else { return }
        decoderLock.lock()
        defer { decoderLock.unlock() }
        if state == .flush {
            decoderMap.values.forEach { $0.doFlushCodec() }
            transition(from: .flush, to: .decoding)
        }
        if state == .decoding {
            doDecode(packet: packet)
        }
    }

    func getOutputRender(where predicate: (Frame, Int) -> Bool = { _, _ in true }) -> Frame? {
        let outputFecthRender = outputRenderQueue.pop(waitWhile: { false }, where: predicate)
        if outputFecthRender == nil {
            if state == .finished, frameCount == 0 {
                delegate?.codecDidFinished(track: self)
            }
        }
        return outputFecthRender
    }

    /// Tears every decoder down. Callers must not be holding `decoderLock`.
    ///
    /// Both decode paths hold `decoderLock` while accessing the codec resources.
    /// VideoToolbox callbacks can use the frame queue and state lock while teardown
    /// holds this lock. Retiring a session wakes any callbacks waiting for space.
    fileprivate func shutdownDecoders() {
        decoderLock.lock()
        defer { decoderLock.unlock() }
        let decoders = decoderMap.values
        decoderMap.removeAll()
        decoders.forEach { $0.shutdown() }
    }

    func shutdown() {
        // Never skip on `.idle`: shutdown can race the first decode() and a
        // track left idle would later be started on a torn-down item.
        state = .closed
        stateLock.withLock {
            loopPackets.removeAll()
            loopPacketsGeneration &+= 1
            latestSubtitleStart = nil
            resetVideoSeekPreview()
        }
        outputRenderQueue.shutdown()
        shutdownDecoders()
    }

    private struct OutputDecision {
        var shouldOutput: Bool
        /// When non-nil, an open-ended subtitle cue that starts before this
        /// (cue-relative) time was superseded before the seek target. It must
        /// not stay queued: the replacement or clear frame that retired it may
        /// itself end before the target and be discarded.
        var supersededOpenCueStart: TimeInterval?
    }

    private func outputDecision(
        for frame: MEFrame,
        from assetTrack: FFmpegAssetTrack,
        isCurrent: () -> Bool,
        loopBatchGeneration: UInt64?
    ) -> OutputDecision {
        stateLock.withLock {
            guard _state != .flush, _state != .closed, isCurrent() else {
                return OutputDecision(shouldOutput: false, supersededOpenCueStart: nil)
            }
            // A loop-handoff batch must not publish into a timeline that a
            // seek or a new cycle replaced while it decoded. Checked here,
            // under the same lock that guards the generation, because the
            // `isCurrent` closure is not allowed to take `stateLock` again.
            if let loopBatchGeneration, loopPacketsGeneration != loopBatchGeneration {
                return OutputDecision(shouldOutput: false, supersededOpenCueStart: nil)
            }
            if let subtitleFrame = frame as? SubtitleFrame {
                let cueStart = subtitleFrame.part.start
                let isOpenEnded = subtitleFrame.part.end == .infinity
                // Cue times are container-relative while the seek target is
                // absolute.
                let containerStart = assetTrack.startTime.seconds
                let absoluteStart = containerStart.isFinite ? cueStart + containerStart : cueStart
                // Enforce the epoch's superseded-open-cue watermark even after
                // a future finite cue clears `_seekTime`: a late open-ended cue
                // that started strictly before an already-observed cue at or
                // before the seek target must not reappear. Same-timestamp cues
                // (dual-line subtitles) use strict `<` and do not supersede.
                if isOpenEnded, let latest = latestSubtitleStart, cueStart < latest {
                    return OutputDecision(shouldOutput: false, supersededOpenCueStart: nil)
                }
                if _seekTime > 0 {
                    let seekTime = _seekTime
                    // Cues observed at or before the target advance the
                    // watermark, including expired cues the accurate-seek
                    // filter drops below: either way they clear every
                    // open-ended cue that began earlier. A cue after the
                    // target has not played yet and must not supersede one
                    // that is still on screen at the target.
                    if absoluteStart <= seekTime {
                        if let latest = latestSubtitleStart {
                            if cueStart > latest {
                                latestSubtitleStart = cueStart
                            }
                        } else {
                            latestSubtitleStart = cueStart
                        }
                    }
                    var supersededOpenCueStart: TimeInterval?
                    if absoluteStart < seekTime {
                        supersededOpenCueStart = cueStart
                    }
                    // An open-ended cue (no duration in the container) never
                    // expires on its own; the accurate-seek filter must not
                    // drop it while it is still on screen. `_seekTime` stays
                    // set so the next finite cue is still filtered.
                    if isOpenEnded {
                        return OutputDecision(shouldOutput: true, supersededOpenCueStart: supersededOpenCueStart)
                    }
                    // Compare the cue's exact end time instead of the end tick
                    // count: on a coarse time base (e.g. 1/100) rescaling
                    // 1,001 ms down to 100 ticks made a cue still on screen at
                    // the seek target look expired.
                    let absoluteEnd = containerStart.isFinite ? subtitleFrame.part.end + containerStart : subtitleFrame.part.end
                    guard absoluteEnd >= seekTime else {
                        return OutputDecision(shouldOutput: false, supersededOpenCueStart: supersededOpenCueStart)
                    }
                    _seekTime = 0
                    return OutputDecision(shouldOutput: true, supersededOpenCueStart: supersededOpenCueStart)
                }
                return OutputDecision(shouldOutput: true, supersededOpenCueStart: nil)
            }
            if _seekTime > 0 {
                let offset = seekOnPresentationTimeline ? (frame as? PlaybackFrame)?.presentationOffset.seconds ?? 0 : 0
                let seekTime = _seekTime - offset
                if let videoFrame = frame as? VideoVTBFrame {
                    // VideoToolbox can deliver an older PTS after an eligible
                    // frame, including while the decoder is finishing at EOF.
                    let reachesTarget = frame.seconds >= seekTime
                    if reachesTarget {
                        hasVideoFrameAtOrAfterSeek = true
                        lastVideoFrameBeforeSeek = nil
                    } else if !hasVideoFrameAtOrAfterSeek,
                              frame.seconds.isFinite,
                              lastVideoFrameBeforeSeek.map({ $0.seconds < frame.seconds }) ?? true {
                        lastVideoFrameBeforeSeek = videoFrame
                    }
                    return OutputDecision(shouldOutput: reachesTarget, supersededOpenCueStart: nil)
                }
                if let audioFrame = frame as? AudioFrame {
                    guard audioFrame.trimSamples(before: seekTime) else {
                        return OutputDecision(shouldOutput: false, supersededOpenCueStart: nil)
                    }
                    _seekTime = 0
                    return OutputDecision(shouldOutput: true, supersededOpenCueStart: nil)
                }
                let (timestamp, overflow) = frame.timestamp.addingReportingOverflow(frame.duration)
                let overlapsTarget = !overflow && timestamp > 0 && frame.timebase.cmtime(for: timestamp).seconds >= seekTime
                guard overlapsTarget else {
                    return OutputDecision(shouldOutput: false, supersededOpenCueStart: nil)
                }
                _seekTime = 0
                return OutputDecision(shouldOutput: true, supersededOpenCueStart: nil)
            }
            return OutputDecision(shouldOutput: true, supersededOpenCueStart: nil)
        }
    }

    private func enqueue(
        _ frame: MEFrame,
        from assetTrack: FFmpegAssetTrack,
        segmentEpoch: UInt64,
        presentationOffset: CMTime,
        isCurrent: () -> Bool,
        loopBatchGeneration: UInt64? = nil
    ) {
        (frame as? PlaybackFrame)?.presentationOffset = presentationOffset
        let decision = outputDecision(
            for: frame,
            from: assetTrack,
            isCurrent: isCurrent,
            loopBatchGeneration: loopBatchGeneration
        )
        if let supersededOpenCueStart = decision.supersededOpenCueStart {
            // Retire the open-ended cue this frame replaced on the old
            // timeline. Queue operations run outside `stateLock`: producers
            // take the queue lock and then read `_state`, so nesting the two
            // would invert the lock order.
            outputRenderQueue.removeAll { item in
                guard let cue = item as? SubtitleFrame else { return false }
                return cue.part.end == .infinity && cue.part.start < supersededOpenCueStart
            }
        }
        guard decision.shouldOutput else { return }
        if let frame = frame as? Frame {
            self.outputRenderQueue.push(frame, segmentEpoch: segmentEpoch) {
                let state = self.state
                return state != .flush && state != .closed && isCurrent()
                    && (loopBatchGeneration.map { self.loopBatchIsCurrent($0) } ?? true)
                    && (assetTrack.mediaType != .audio || assetTrack.isEnabled)
            }
            // A container that declares no frame rate (0/0) must not
            // zero the pacing rate: loadedTime divides by it.
            if assetTrack.nominalFrameRate > 0 {
                self.outputRenderQueue.fps = assetTrack.nominalFrameRate
            }
        }
    }

    /// A seek sets .flush and wakes blocked render producers before the worker
    /// takes decoderLock to flush the codec. Check validity at both boundaries.
    fileprivate func drainDecoders(whileValid: () -> Bool) {
        decoderLock.withLock {
            for decoder in decoderMap.values {
                guard whileValid() else { break }
                if let decoder = decoder as? VideoToolboxDecode {
                    decoder.drain()
                } else if let decoder = decoder as? FFmpegDecode, decoder.assetTrack.isEnabled {
                    decoder.drain(whileValid: whileValid) { result in
                        switch result {
                        case let .success(frame):
                            self.enqueue(frame, from: decoder.assetTrack, segmentEpoch: self.segmentEpoch,
                                         presentationOffset: self.presentationOffset, isCurrent: { true })
                        case let .failure(error):
                            self.failDecoding(error)
                        }
                    }
                }
            }
        }
    }

    /// Records one healthy hardware frame, including on the VT callback thread.
    private func noteHardwareFrame(isCurrent: () -> Bool, loopBatchGeneration: UInt64?) {
        stateLock.lock()
        defer { stateLock.unlock() }
        guard _state == .decoding, isCurrent(),
              loopBatchGeneration.map({ loopPacketsGeneration == $0 }) ?? true,
              vtFramesSinceRecovery < Self.vtFramesForStablePlayback else { return }
        vtFramesSinceRecovery += 1
        if vtFramesSinceRecovery == Self.vtFramesForStablePlayback {
            // Hardware has been fine for a while, so the next failure gets one
            // more chance at a fresh hardware session before software.
            vtConsecutiveFailures = 0
        }
    }

    /// Records a hardware failure on the decode thread and returns the count.
    private func noteHardwareFailure() -> Int {
        stateLock.lock()
        vtConsecutiveFailures += 1
        vtFramesSinceRecovery = 0
        let failures = vtConsecutiveFailures
        stateLock.unlock()
        return failures
    }

    private var lastPacketBytes: Int64 = 0
    private var lastPacketSeconds = Double(-1)
    /// Guards `_bitrate`, which is written on the decode thread for every
    /// packet and read from the main-thread snapshot poll.
    private let bitrateLock = NSLock()
    private var _bitrate = Double(0)
    /// Bytes per second measured by the rolling one-second window. 0 until the
    /// first window closes, and never NaN/infinite: `doDecode` refuses
    /// non-finite packet timestamps, which used to latch this at NaN forever
    /// (NaN fails every comparison, so no later window ever reset it).
    var bitrate: Double {
        bitrateLock.withLock { _bitrate }
    }

    // Called under decoderLock, in each track's packet order. Use DTS to
    // distinguish a timestamp reset from reordered video preroll. For
    // audio, PTS also works when DTS is absent. Drain delayed frames
    // under the old cutoff before decoding the new epoch's first packet.
    private func handleTimestampDiscontinuity(at packet: Packet) {
        guard timestampsMayDiscontinue, let corePacket = packet.corePacket else { return }
        let startsTimelineDiscontinuity = packet.startsTimestampDiscontinuity
        if mediaType == .subtitle {
            // Subtitles are sparse: long gaps between cues are normal, not
            // discontinuities. Only advance the epoch when the HLS timeline
            // explicitly transitions this stream onto a new offset.
            guard startsTimelineDiscontinuity else { return }
            let didEndEpoch = stateLock.withLock { () -> Bool in
                guard _state == .decoding else { return false }
                if !seekOnPresentationTimeline { _seekTime = 0 }
                return true
            }
            if didEndEpoch {
                segmentEpoch &+= 1
                decoderMap.values.forEach { $0.doFlushCodec() }
            }
            return
        }
        let dts = corePacket.pointee.dts
        let timestamp = dts == Int64.min && mediaType == .audio ? corePacket.pointee.pts : dts
        guard timestamp != Int64.min else { return }
        let seconds = packet.timebase.cmtime(for: timestamp).seconds
        guard seconds.isFinite else { return }
        // The HLS presentation timeline anchored a discontinuity here. Drain
        // delayed frames of the old epoch before this packet, so a decoder's
        // reordered output keeps its original offset instead of inheriting the
        // new one.
        let batch = stateLock.withLock { () -> UInt64? in
            guard _state == .decoding,
                  startsTimelineDiscontinuity || _seekTime > 0 || mediaType == .video else { return nil }
            defer { lastPacketDecodeTime = seconds }
            guard let previous = lastPacketDecodeTime,
                  startsTimelineDiscontinuity || seconds < previous || (_seekTime > 0 && seconds - previous > 10) else { return nil }
            return loopPacketsGeneration
        }
        guard let batch else { return }
        drainDecoders { self.state == .decoding && self.loopBatchIsCurrent(batch) }
        let didEndEpoch = stateLock.withLock {
            guard _state == .decoding, loopPacketsGeneration == batch else { return false }
            if !seekOnPresentationTimeline { _seekTime = 0 }
            resetVideoSeekPreview()
            lastPacketDecodeTime = seconds
            return true
        }
        if didEndEpoch {
            segmentEpoch &+= 1
            decoderMap.values.forEach { $0.doFlushCodec() }
        }
    }

    fileprivate func doDecode(packet: Packet, loopBatchGeneration: UInt64? = nil) {
        // Rolling one-second window over every packet. The old keyframe-gated
        // estimator only sampled between keyframes, so long-GOP live streams
        // reported 0 for seconds and then a full-GOP burst, and streams whose
        // first keyframes were more than a second apart never reported at all.
        let packetBytes = Int64(max(0, packet.size))
        lastPacketBytes = addClamped(lastPacketBytes, packetBytes)
        if packet.assetTrack.mediaType != .subtitle {
            let seconds = packet.seconds
            // A packet whose timestamp failed to convert is `nan`; computing
            // `nan - lastPacketSeconds` then poisoned the window permanently.
            if seconds.isFinite {
                let diff = seconds - lastPacketSeconds
                if lastPacketSeconds < 0 || diff < -2.0 {
                    // First packet after open, or a real backwards jump (seek):
                    // restart the window. Ignore small negative deltas from HEVC/H.264
                    // B-frame PTS reordering so bitrate does not reset to 0 every GOP.
                    lastPacketBytes = packetBytes
                    lastPacketSeconds = seconds
                    setBitrate(0)
                } else if diff >= 1 {
                    let sample = Double(lastPacketBytes) / diff
                    // EMA smooths B-frame and burst jitter across windows.
                    let previous = bitrate
                    let smoothed = previous > 0 ? previous * 0.7 + sample * 0.3 : sample
                    setBitrate(smoothed.isFinite && smoothed > 0 ? smoothed : 0)
                    lastPacketBytes = 0
                    lastPacketSeconds = seconds
                }
            }
        }
        decodePacket(packet, loopBatchGeneration: loopBatchGeneration)
    }

    private func setBitrate(_ value: Double) {
        bitrateLock.withLock { _bitrate = value }
    }

    // Called with decoderLock held, including synchronous retries of this packet.
    private func decodePacket(_ packet: Packet, loopBatchGeneration: UInt64? = nil) {
        let decodeGeneration: UInt64? = stateLock.withLock {
            guard _state == .decoding else { return nil }
            if let packetEpoch = packet.timelineEpoch, packetEpoch < _timelineEpoch {
                return nil
            }
            return loopPacketsGeneration
        }
        guard let decodeGeneration, let assetTrack = packet.assetTrack else { return }
        // A packet may already have been popped when a live audio switch
        // flushes the queue. Its disabled stream must not refill that queue.
        guard assetTrack.mediaType != .audio || assetTrack.isEnabled else { return }
        handleTimestampDiscontinuity(at: packet)
        guard state == .decoding else { return }
        let segmentEpoch = self.segmentEpoch
        let presentationOffset = packet.presentationOffset
        self.presentationOffset = presentationOffset
        let trackID = packet.assetTrack.trackID
        var decoder = decoderMap.value(for: trackID, default: makeDecode(assetTrack: packet.assetTrack))
        if let fixedFormat = decoder as? VideoToolboxDecode, fixedFormat.retireIfFormatChanged(packet: packet) {
            // Let libavcodec track the active parameter-set IDs and reconfigure
            // VideoToolbox. Feed it the packet that introduced the change.
            decoder = FFmpegDecode(assetTrack: packet.assetTrack, options: options)
            decoderMap[trackID] = decoder
        }
        let hardwareDecoder = decoder as? VideoToolboxDecode
        let usesVideoToolbox = hardwareDecoder != nil
//        var startTime = CACurrentMediaTime()
        // A VideoToolbox session may retain pending output callbacks.
        let completion: (Result<MEFrame, Error>, () -> Bool) -> Void = { [weak self, weak hardwareDecoder] result, isCurrent in
            guard let self else {
                return
            }
            do {
//                if packet.assetTrack.mediaType == .video {
//                    print("[video] decode time: \(CACurrentMediaTime()-startTime)")
//                    startTime = CACurrentMediaTime()
//                }
                let frame = try result.get()
                // A hardware frame came out: this is the only place that decides
                // hardware is healthy again. Runs on the VT callback thread, so
                // it takes `stateLock` only.
                if usesVideoToolbox {
                    self.noteHardwareFrame(isCurrent: isCurrent, loopBatchGeneration: loopBatchGeneration)
                }
                self.enqueue(frame, from: assetTrack, segmentEpoch: segmentEpoch,
                             presentationOffset: presentationOffset, isCurrent: isCurrent,
                             loopBatchGeneration: loopBatchGeneration)
            } catch {
                KSLog("Decoder did Failed : \(error)")
                guard usesVideoToolbox else {
                    self.failDecoding(error)
                    return
                }
                // VideoToolbox callbacks only record failures. The decoder
                // reports them here on the calling thread under decoderLock.
                guard let hardwareDecoder, self.state == .decoding,
                      let current = self.decoderMap[trackID] as? VideoToolboxDecode,
                      current === hardwareDecoder else { return }
                hardwareDecoder.shutdown()
                let failures = self.noteHardwareFailure()
                guard self.state == .decoding else {
                    self.decoderMap.removeValue(forKey: trackID)
                    return
                }
                if failures <= 1, packet.assetTrack.mediaType == .video,
                   let replacement = self.makeHardwareDecode(assetTrack: packet.assetTrack)
                {
                    // First failure on this stream (or after stable hardware
                    // playback): a fresh VT session usually recovers a decoder
                    // that hit kVTInvalidSessionErr mid-stream.
                    self.decoderMap[trackID] = replacement
                    KSLog("VideoCodec rebuilt VideoToolbox session after failure")
                    self.decodePacket(packet, loopBatchGeneration: loopBatchGeneration)
                } else {
                    // Do not touch `self.options.hardwareDecode`: it is shared
                    // with every other track and later playbacks.
                    self.forceSoftwareDecode = true
                    self.decoderMap[trackID] = FFmpegDecode(assetTrack: packet.assetTrack, options: self.options, forceSoftware: true)
                    KSLog("VideoCodec switch to software decompression")
                    self.decodePacket(packet, loopBatchGeneration: loopBatchGeneration)
                }
            }
        }
        if let decoder = hardwareDecoder {
            stateLock.withLock { _isHardwareDecoding = decoder.isHardwareDecoding }
            decoder.decodeFrameWithValidity(from: packet, completionHandler: completion)
        } else if let decoder = decoder as? FFmpegDecode, mediaType == .video {
            let isStillCurrent = {
                self.stateLock.withLock {
                    self._state == .decoding && self.loopPacketsGeneration == decodeGeneration
                }
            }
            decoder.decodeFrame(from: packet, whileValid: isStillCurrent) { result in
                self.stateLock.withLock { self._isHardwareDecoding = decoder.isHardwareDecoding }
                // `completion`'s `isCurrent` runs inside `outputDecision`'s
                // `stateLock` critical section and must not take `stateLock` again.
                completion(result) { true }
            }
            // Codec re-open can switch to software before another frame arrives.
            stateLock.withLock { _isHardwareDecoding = decoder.isHardwareDecoding }
        } else {
            decoder.decodeFrame(from: packet) { completion($0) { true } }
        }
        if options.decodeAudioTime == 0, mediaType == .audio {
            options.decodeAudioTime = CACurrentMediaTime()
        }
        if options.decodeVideoTime == 0, mediaType == .video {
            options.decodeVideoTime = CACurrentMediaTime()
        }
    }
}

final class AsyncPlayerItemTrack<Frame: MEFrame>: SyncPlayerItemTrack<Frame> {
    private let operationQueue = OperationQueue()
    // The worker may flush codecs only after the seek has discarded queued
    // packets. Never take this lock from inside a queue's wait predicate.
    private let packetFlushLock = NSLock()
    private var decodeOperation: BlockOperation?
    // 无缝播放使用的PacketQueue
    private var loopPacketQueue: CircularBuffer<Packet>?
    private var _packetQueue = CircularBuffer<Packet>(initialCapacity: 256, expanding: true, maxCapacity: 4096)
    var packetQueue: CircularBuffer<Packet> { stateLock.withLock { _packetQueue } }
    override var packetCount: Int { packetQueue.count }
    override var packetMaxCount: Int {
        let queue = packetQueue
        return queue.maxCapacity > 0 ? queue.maxCapacity : queue.maxCount
    }
    // A dedicated packet queue can absorb the next cycle while the current
    // cycle's frames render, so this track supports the seamless loop path.
    override var supportsSeamlessLoop: Bool { true }
    override func signalEndOfFile() {
        let queue = stateLock.withLock {
            _isEndOfFile = true
            return _packetQueue
        }
        queue.wake()
    }

    // The worker drains after consuming the last queued packet.
    override func finishSynchronousDecoding() {}

    override var isLoopModel: Bool {
        get { super.isLoopModel }
        set {
            packetFlushLock.lock()
            defer { packetFlushLock.unlock() }
            stateLock.lock()
            guard _state != .closed, _isLoopModel != newValue else {
                stateLock.unlock()
                return
            }
            let queue = _packetQueue
            _isLoopModel = newValue
            // Both edges of a loop cycle start a new subtitle epoch.
            latestSubtitleStart = nil
            if newValue {
                // Same hard packet-memory ceiling as `_packetQueue`.
                loopPacketQueue = CircularBuffer<Packet>(initialCapacity: 256, expanding: true, maxCapacity: 4096)
                _isEndOfFile = true
                stateLock.unlock()
                queue.wake()
            } else if let loopPacketQueue {
                _seekTime = 0
                resetVideoSeekPreview()
                _packetQueue = loopPacketQueue
                self.loopPacketQueue = nil
                stateLock.unlock()
                queue.shutdown()
                decode()
            } else {
                stateLock.unlock()
            }
        }
    }

    required init(mediaType: AVFoundation.AVMediaType, frameCapacity: UInt8, options: KSOptions) {
        super.init(mediaType: mediaType, frameCapacity: frameCapacity, options: options)
        operationQueue.name = "KSPlayer_" + mediaType.rawValue
        operationQueue.maxConcurrentOperationCount = 1
        operationQueue.qualityOfService = .userInteractive
    }

    override func putPacket(packet: Packet) {
        let queue: CircularBuffer<Packet>? = stateLock.withLock {
            guard _state != .closed, _state != .failed else { return nil }
            if let packetEpoch = packet.timelineEpoch, packetEpoch < _timelineEpoch {
                return nil
            }
            return _isLoopModel ? loopPacketQueue : _packetQueue
        }
        queue?.push(packet) {
            let state = self.state
            return state != .closed && state != .failed
        }
    }

    override func decode() {
        let operation = BlockOperation()
        operation.addExecutionBlock { [weak self, weak operation] in
            guard let self, let operation else { return }
            Thread.current.name = self.operationQueue.name
            Thread.current.stackSize = KSOptions.stackSize
            self.decodeThread(operation: operation)
        }
        operation.queuePriority = .veryHigh
        operation.qualityOfService = .userInteractive
        stateLock.lock()
        let workerIsExiting = (_state == .finished || _state == .failed) && decodeOperation?.isExecuting == true
        let canStart = _state != .closed && ((decodeOperation?.isFinished ?? true) || workerIsExiting)
        if _state != .closed {
            _isEndOfFile = false
        }
        if canStart {
            decodeOperation = operation
        }
        stateLock.unlock()
        guard canStart else { return }
        operationQueue.addOperation(operation)
    }

    private func decodeThread(operation: BlockOperation) {
        let initialState: MECodecState? = stateLock.withLock {
            guard decodeOperation === operation, _state != .closed else { return nil }
            if _state != .flush { _state = .decoding }
            return _state
        }
        guard let initialState else {
            // Shut down before the thread started: nothing to decode.
            return
        }
        if initialState == .decoding {
            decoderLock.withLock { decoderMap.values.forEach { $0.decode() } }
        }
        outerLoop: while !operation.isCancelled {
            guard let currentState = stateLock.withLock({ decodeOperation === operation ? _state : nil }) else {
                // A loop restart has already queued a replacement worker.
                shutdownDecoders()
                break
            }
            switch currentState {
            case .idle:
                break outerLoop
            case .failed, .finished, .closed:
                let shouldExit = stateLock.withLock {
                    guard decodeOperation === operation else { return true }
                    // A seek may have revived this worker since it saw EOF.
                    guard _state == currentState else { return false }
                    decodeOperation = nil
                    return true
                }
                guard shouldExit else { continue }
                if currentState == .failed {
                    // Release a demux producer blocked at the packet ceiling.
                    let queues = stateLock.withLock { (_packetQueue, loopPacketQueue) }
                    queues.0.wake()
                    queues.1?.wake()
                }
                shutdownDecoders()
                break outerLoop
            case .flush:
                decoderLock.withLock {
                    packetFlushLock.withLock {
                        guard state == .flush else { return }
                        decoderMap.values.forEach { $0.doFlushCodec() }
                        transition(from: .flush, to: .decoding)
                    }
                }
            case .decoding:
                let queue = packetQueue
                guard let packet = queue.pop(waitWhile: {
                    stateLock.withLock { _state == .decoding && !_isEndOfFile && _packetQueue === queue }
                }, where: { _, _ in
                    stateLock.withLock { _state == .decoding && _packetQueue === queue }
                }) else {
                    let atEOF = {
                        self.stateLock.withLock {
                            self._state == .decoding && self._isEndOfFile && self._packetQueue === queue
                        }
                    }
                    guard queue.count == 0, atEOF() else { continue }
                    drainDecoders(whileValid: atEOF)
                    stateLock.withLock {
                        if _state == .decoding, _isEndOfFile, _packetQueue === queue, queue.count == 0 {
                            _state = .finished
                            if mediaType != .video { _seekTime = 0 }
                            latestSubtitleStart = nil
                        }
                    }
                    continue
                }
                autoreleasepool {
                    decoderLock.lock()
                    if stateLock.withLock({ _state == .decoding && _packetQueue === queue }) {
                        doDecode(packet: packet)
                    }
                    decoderLock.unlock()
                }
            }
        }
    }

    override func flushDecodedFrames(seekTarget: TimeInterval, onPresentationTimeline: Bool = false, timelineEpoch: UInt64? = nil) {
        packetFlushLock.withLock {
            super.flushDecodedFrames(seekTarget: seekTarget, onPresentationTimeline: onPresentationTimeline, timelineEpoch: timelineEpoch)
            let queues = stateLock.withLock {
                let queues = (_packetQueue, loopPacketQueue)
                loopPacketQueue = nil
                return queues
            }
            queues.0.flush()
            queues.1?.shutdown()
        }
        decode()
    }

    override func shutdown() {
        stateLock.lock()
        _state = .closed
        resetVideoSeekPreview()
        let op = decodeOperation
        let queue = _packetQueue
        let loopQueue = loopPacketQueue
        loopPacketQueue = nil
        stateLock.unlock()
        op?.cancel()
        outputRenderQueue.shutdown()
        queue.shutdown()
        loopQueue?.shutdown()
        // Wait for in-flight codec work after waking blocked render producers.
        // The closed state prevents the worker from submitting another packet.
        shutdownDecoders()
    }
}

public extension Dictionary {
    mutating func value(for key: Key, default defaultValue: @autoclosure () -> Value) -> Value {
        if let value = self[key] {
            return value
        } else {
            let value = defaultValue()
            self[key] = value
            return value
        }
    }
}

protocol DecodeProtocol {
    func decode()
    func decodeFrame(from packet: Packet, completionHandler: @escaping (Result<MEFrame, Error>) -> Void)
    func doFlushCodec()
    func shutdown()
}

extension SyncPlayerItemTrack {
    /// Consecutive hardware frames that count as "hardware is healthy again".
    /// (Stored statics are not allowed in this generic class, so it lives here.)
    fileprivate static var vtFramesForStablePlayback: Int { 5 }

    func makeDecode(assetTrack: FFmpegAssetTrack) -> DecodeProtocol {
        autoreleasepool {
            if mediaType == .subtitle {
                return SubtitleDecode(assetTrack: assetTrack, options: options)
            } else {
                // `forceSoftwareDecode` is per track (either a VT failure fallback
                // or a per-stream override such as rotation/deinterlace filters);
                // `options.hardwareDecode` stays untouched so other tracks keep hardware.
                let forceSoftware = forceSoftwareDecode || assetTrack.forceSoftwareDecode
                if mediaType == .video, options.asynchronousDecompression, options.hardwareDecode, !forceSoftware,
                   let decoder = makeHardwareDecode(assetTrack: assetTrack)
                {
                    return decoder
                } else {
                    return FFmpegDecode(assetTrack: assetTrack, options: options, forceSoftware: forceSoftware)
                }
            }
        }
    }

    /// Builds a fresh hardware decoder for `assetTrack`, or nil when
    /// VideoToolbox is off, software decode is forced, or a session cannot open.
    func makeHardwareDecode(assetTrack: FFmpegAssetTrack) -> VideoToolboxDecode? {
        guard mediaType == .video, options.asynchronousDecompression, options.hardwareDecode,
              !forceSoftwareDecode, !assetTrack.forceSoftwareDecode
        else {
            return nil
        }
        guard let session = DecompressionSession(assetTrack: assetTrack, options: options) else {
            return nil
        }
        return VideoToolboxDecode(session: session) { [weak outputRenderQueue] in
            outputRenderQueue?.wake()
        }
    }
}
