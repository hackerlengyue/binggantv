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
    var isEndOfFile: Bool { get set }
    var isDrained: Bool { get }
    var delegate: CodecCapacityDelegate? { get set }
    func decode()
    func seek(time: TimeInterval)
    func putPacket(packet: Packet)
    func signalEndOfFile()
    func finishSynchronousDecoding()
//    func getOutputRender<Frame: ObjectQueueItem>(where predicate: ((Frame) -> Bool)?) -> Frame?
    func shutdown()
}

class SyncPlayerItemTrack<Frame: MEFrame>: PlayerItemTrackProtocol, CustomStringConvertible {
    fileprivate var _seekTime = 0.0
    var seekTime: TimeInterval {
        get { stateLock.withLock { _seekTime } }
        set { stateLock.withLock { _seekTime = newValue } }
    }
    fileprivate let options: KSOptions
    fileprivate let decoderLock = NSRecursiveLock()
    fileprivate var decoderMap = [Int32: DecodeProtocol]()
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
                _seekTime = 0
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
            _seekTime = 0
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
                _seekTime = 0
            }
        }
    }

    var packetCount: Int { 0 }
    let description: String
    weak var delegate: CodecCapacityDelegate?
    let mediaType: AVFoundation.AVMediaType
    let outputRenderQueue: CircularBuffer<Frame>
    fileprivate var _isLoopModel = false
    var isLoopModel: Bool {
        get { stateLock.withLock { _isLoopModel } }
        set { stateLock.withLock { _isLoopModel = newValue } }
    }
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
        flushDecodedFrames(seekTarget: options.isAccurateSeek ? time : 0)
    }

    func flushDecodedFrames(seekTarget: TimeInterval = 0) {
        stateLock.lock()
        guard _state != .closed else {
            stateLock.unlock()
            return
        }
        _seekTime = seekTarget
        _isEndOfFile = false
        _isLoopModel = false
        _state = .flush
        stateLock.unlock()
        outputRenderQueue.flush()
    }

    func putPacket(packet: Packet) {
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
        outputRenderQueue.shutdown()
        shutdownDecoders()
    }

    private func shouldOutput(_ frame: MEFrame, isCurrent: () -> Bool) -> Bool {
        stateLock.withLock {
            guard _state != .flush, _state != .closed, isCurrent() else { return false }
            if _seekTime > 0 {
                let (timestamp, overflow) = frame.timestamp.addingReportingOverflow(frame.duration)
                guard !overflow, timestamp > 0, frame.timebase.cmtime(for: timestamp).seconds >= _seekTime else {
                    return false
                }
                _seekTime = 0
            }
            return true
        }
    }

    private func enqueue(_ frame: MEFrame, from assetTrack: FFmpegAssetTrack, isCurrent: () -> Bool) {
        guard self.shouldOutput(frame, isCurrent: isCurrent) else { return }
        if let frame = frame as? Frame {
            self.outputRenderQueue.push(frame) {
                let state = self.state
                return state != .flush && state != .closed && isCurrent()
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
            for case let decoder as FFmpegDecode in decoderMap.values where decoder.assetTrack.isEnabled {
                decoder.drain(whileValid: whileValid) { result in
                    switch result {
                    case let .success(frame):
                        self.enqueue(frame, from: decoder.assetTrack, isCurrent: { true })
                    case let .failure(error):
                        self.failDecoding(error)
                    }
                }
            }
        }
    }

    /// Records one healthy hardware frame, including on the VT callback thread.
    private func noteHardwareFrame(isCurrent: () -> Bool) {
        stateLock.lock()
        defer { stateLock.unlock() }
        guard _state == .decoding, isCurrent(), vtFramesSinceRecovery < Self.vtFramesForStablePlayback else { return }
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

    fileprivate func doDecode(packet: Packet) {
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
        decodePacket(packet)
    }

    private func setBitrate(_ value: Double) {
        bitrateLock.withLock { _bitrate = value }
    }

    // Called with decoderLock held, including synchronous retries of this packet.
    private func decodePacket(_ packet: Packet) {
        guard state == .decoding, let assetTrack = packet.assetTrack else { return }
        // A packet may already have been popped when a live audio switch
        // flushes the queue. Its disabled stream must not refill that queue.
        guard assetTrack.mediaType != .audio || assetTrack.isEnabled else { return }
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
                    self.noteHardwareFrame(isCurrent: isCurrent)
                }
                self.enqueue(frame, from: assetTrack, isCurrent: isCurrent)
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
                    self.decodePacket(packet)
                } else {
                    // Do not touch `self.options.hardwareDecode`: it is shared
                    // with every other track and later playbacks.
                    self.forceSoftwareDecode = true
                    self.decoderMap[trackID] = FFmpegDecode(assetTrack: packet.assetTrack, options: self.options, forceSoftware: true)
                    KSLog("VideoCodec switch to software decompression")
                    self.decodePacket(packet)
                }
            }
        }
        if let decoder = hardwareDecoder {
            stateLock.withLock { _isHardwareDecoding = decoder.isHardwareDecoding }
            decoder.decodeFrameWithValidity(from: packet, completionHandler: completion)
        } else if let decoder = decoder as? FFmpegDecode, mediaType == .video {
            decoder.decodeFrame(from: packet) { result in
                self.stateLock.withLock { self._isHardwareDecoding = decoder.isHardwareDecoding }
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
            if newValue {
                // Same hard packet-memory ceiling as `_packetQueue`.
                loopPacketQueue = CircularBuffer<Packet>(initialCapacity: 256, expanding: true, maxCapacity: 4096)
                _isEndOfFile = true
                stateLock.unlock()
                queue.wake()
            } else if let loopPacketQueue {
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
                            _seekTime = 0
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

    override func flushDecodedFrames(seekTarget: TimeInterval) {
        packetFlushLock.withLock {
            super.flushDecodedFrames(seekTarget: seekTarget)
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
                // `forceSoftwareDecode` is per track; `options.hardwareDecode` stays
                // untouched so other tracks keep their hardware path.
                if mediaType == .video, options.asynchronousDecompression, options.hardwareDecode, !forceSoftwareDecode,
                   let decoder = makeHardwareDecode(assetTrack: assetTrack)
                {
                    return decoder
                } else {
                    return FFmpegDecode(assetTrack: assetTrack, options: options, forceSoftware: forceSoftwareDecode)
                }
            }
        }
    }

    /// Builds a fresh hardware decoder for `assetTrack`, or nil when
    /// VideoToolbox is off, shutting down, or cannot open a session.
    func makeHardwareDecode(assetTrack: FFmpegAssetTrack) -> VideoToolboxDecode? {
        guard mediaType == .video, options.asynchronousDecompression, options.hardwareDecode else {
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
