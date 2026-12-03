//
//  AudioEnginePlayer.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/11.
//

import AVFoundation
import CoreAudio
import os

public protocol AudioOutput: FrameOutput {
    var playbackRate: Float { get set }
    var volume: Float { get set }
    var isMuted: Bool { get set }
    init()
    func prepare(audioFormat: AVAudioFormat)
}

public protocol AudioDynamicsProcessor {
    var audioUnitForDynamicsProcessor: AudioUnit { get }
}

public extension AudioDynamicsProcessor {
    var attackTime: Float {
        get {
            var value = AudioUnitParameterValue(1.0)
            AudioUnitGetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_AttackTime, kAudioUnitScope_Global, 0, &value)
            return value
        }
        set {
            AudioUnitSetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_AttackTime, kAudioUnitScope_Global, 0, AudioUnitParameterValue(newValue), 0)
        }
    }

    var releaseTime: Float {
        get {
            var value = AudioUnitParameterValue(1.0)
            AudioUnitGetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_ReleaseTime, kAudioUnitScope_Global, 0, &value)
            return value
        }
        set {
            AudioUnitSetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_ReleaseTime, kAudioUnitScope_Global, 0, AudioUnitParameterValue(newValue), 0)
        }
    }

    var threshold: Float {
        get {
            var value = AudioUnitParameterValue(1.0)
            AudioUnitGetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_Threshold, kAudioUnitScope_Global, 0, &value)
            return value
        }
        set {
            AudioUnitSetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_Threshold, kAudioUnitScope_Global, 0, AudioUnitParameterValue(newValue), 0)
        }
    }

    var expansionRatio: Float {
        get {
            var value = AudioUnitParameterValue(1.0)
            AudioUnitGetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_ExpansionRatio, kAudioUnitScope_Global, 0, &value)
            return value
        }
        set {
            AudioUnitSetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_ExpansionRatio, kAudioUnitScope_Global, 0, AudioUnitParameterValue(newValue), 0)
        }
    }

    var overallGain: Float {
        get {
            var value = AudioUnitParameterValue(1.0)
            AudioUnitGetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_OverallGain, kAudioUnitScope_Global, 0, &value)
            return value
        }
        set {
            AudioUnitSetParameter(audioUnitForDynamicsProcessor, kDynamicsProcessorParam_OverallGain, kAudioUnitScope_Global, 0, AudioUnitParameterValue(newValue), 0)
        }
    }
}

public final class AudioEngineDynamicsPlayer: AudioEnginePlayer, AudioDynamicsProcessor {
    private let dynamicsProcessor = AVAudioUnitEffect(audioComponentDescription:
        AudioComponentDescription(componentType: kAudioUnitType_Effect,
                                  componentSubType: kAudioUnitSubType_DynamicsProcessor,
                                  componentManufacturer: kAudioUnitManufacturer_Apple,
                                  componentFlags: 0,
                                  componentFlagsMask: 0))
    public var audioUnitForDynamicsProcessor: AudioUnit {
        dynamicsProcessor.audioUnit
    }

    override func audioNodes() -> [AVAudioNode] {
        var nodes: [AVAudioNode] = [dynamicsProcessor]
        nodes.append(contentsOf: super.audioNodes())
        return nodes
    }

    public required init() {
        super.init()
        engine.attach(dynamicsProcessor)
    }
}

public class AudioEnginePlayer: AudioOutput {
    public let engine = AVAudioEngine()
    private var sourceNode: AVAudioSourceNode?
    private var sourceNodeAudioFormat: AVAudioFormat?
    private var renderNotifyRegistration: (outputNode: AVAudioOutputNode, unit: AudioUnit)?
    /// Guarded by `engineLock`: bounded retry while the hardware output format is
    /// transiently invalid (AirPods / HDMI / HomePod route switches report 0 Hz / 0 ch).
    private var pendingOutputRebuild: DispatchWorkItem?
    private var outputRebuildAttempts = 0
    private var outputRebuildGeneration: UInt64 = 0
    private static let maxOutputRebuildAttempts = 5
    private static let outputRebuildRetryDelay: TimeInterval = 0.2
//    private let reverb = AVAudioUnitReverb()
//    private let nbandEQ = AVAudioUnitEQ()
//    private let distortion = AVAudioUnitDistortion()
//    private let delay = AVAudioUnitDelay()
    private let timePitch = AVAudioUnitTimePitch()
    private let renderState = AudioEngineRenderState()
    private let engineLock = NSLock()
    private var desiredVolume: Float = 1.0
    private var isPlayingDesired = false
    private var outputGraphNeedsRebuild = false
    private var configurationGeneration: UInt64 = 0
    private var configurationChangeObserver: NSObjectProtocol?
    var outputCallbacksInstalled: (configurationChange: Bool, renderNotify: Bool) {
        engineLock.withLock { (configurationChangeObserver != nil, renderNotifyRegistration != nil) }
    }
    public var renderSource: OutputRenderSourceDelegate? {
        get { renderState.renderSource }
        set { renderState.renderSource = newValue }
    }

    public var playbackRate: Float {
        get {
            engineLock.withLock { timePitch.rate }
        }
        set {
            engineLock.lock()
            defer { engineLock.unlock() }
            let clamped = min(32, max(1 / 32, newValue))
            timePitch.rate = clamped
            timePitch.bypass = abs(clamped - 1.0) < 0.001
            refreshOutputLatency()
        }
    }

    public var volume: Float {
        get {
            engineLock.withLock { sourceNode?.volume ?? desiredVolume }
        }
        set {
            engineLock.lock()
            defer { engineLock.unlock() }
            // Hardware volume is 0...1; levels above 100% travel through
            // softwareGain and the render callback's soft clipper.
            desiredVolume = min(1, max(0, newValue))
            sourceNode?.volume = desiredVolume
        }
    }

    /// softwareGain amplifies the PCM stream above the hardware volume ceiling.
    /// It is safe to set from the UI thread; the render callback reads it under
    /// the same lock as the format state.
    public var softwareGain: Float {
        get {
            engineLock.withLock { renderState.currentSoftwareGain }
        }
        set {
            engineLock.lock()
            defer { engineLock.unlock() }
            renderState.setSoftwareGain(newValue)
        }
    }

    public var isMuted: Bool {
        get {
            engineLock.withLock { engine.mainMixerNode.outputVolume == 0.0 }
        }
        set {
            engineLock.withLock { engine.mainMixerNode.outputVolume = newValue ? 0.0 : 1.0 }
        }
    }

    public required init() {
        engine.attach(timePitch)
        timePitch.bypass = abs(timePitch.rate - 1.0) < 0.001
        renderState.prepareAudioFormat = { [weak self] format, generation in
            guard let self else { return }
            self.prepare(audioFormat: format, renderGeneration: generation)
            self.renderState.finishPreparingFormat(generation: generation)
        }
    }

    private func observeConfigurationChanges() {
        #if os(macOS)
        guard configurationChangeObserver == nil else { return }
        let generation = configurationGeneration
        configurationChangeObserver = NotificationCenter.default.addObserver(forName: .AVAudioEngineConfigurationChange, object: engine, queue: nil) { [weak self] _ in
            DispatchQueue.main.async { [weak self] in
                self?.rebuildAfterOutputFormatChange(configurationGeneration: generation)
            }
        }
        #endif
    }

    deinit {
        shutdown()
    }

    public func shutdown() {
        engineLock.lock()
        defer { engineLock.unlock() }
        guard renderState.beginShutdown() else { return }
        pendingOutputRebuild?.cancel()
        pendingOutputRebuild = nil
        outputRebuildAttempts = 0
        outputGraphNeedsRebuild = false
        isPlayingDesired = false
        configurationGeneration &+= 1
        if let configurationChangeObserver {
            NotificationCenter.default.removeObserver(configurationChangeObserver)
            self.configurationChangeObserver = nil
        }
        engine.stop()
        removeRenderNotify()
        engine.reset()
        if let sourceNode {
            engine.detach(sourceNode)
            self.sourceNode = nil
        }
        sourceNodeAudioFormat = nil
    }

    public func prepare(audioFormat: AVAudioFormat) {
        prepare(audioFormat: audioFormat, renderGeneration: nil)
    }

    private func prepare(audioFormat: AVAudioFormat, renderGeneration: UInt64?) {
        engineLock.lock()
        defer { engineLock.unlock() }
        if let renderGeneration {
            guard renderState.canPrepareFormat(generation: renderGeneration) else { return }
        } else {
            renderState.resumeAfterShutdown()
            observeConfigurationChanges()
        }
        guard sourceNodeAudioFormat != audioFormat else { return }
        sourceNodeAudioFormat = audioFormat
        #if !os(macOS)
        try? AVAudioSession.sharedInstance().setPreferredOutputNumberOfChannels(Int(audioFormat.channelCount))
        KSLog("[audio] set preferredOutputNumberOfChannels: \(audioFormat.channelCount)")
        #endif
        KSLog("[audio] outputFormat AudioFormat: \(audioFormat)")
        if let channelLayout = audioFormat.channelLayout {
            KSLog("[audio] outputFormat channelLayout \(channelLayout.channelDescriptions)")
        }
        engine.stop()
        engine.reset()
        if let oldSourceNode = sourceNode {
            engine.detach(oldSourceNode)
            sourceNode = nil
        }
        let newSourceNode = AVAudioSourceNode(format: audioFormat) { [renderState] isSilence, timestamp, frameCount, audioBufferList in
            let ioData = UnsafeMutableAudioBufferListPointer(audioBufferList)
            guard timestamp.pointee.mSampleTime != 0 else {
                // Never hand stale buffer contents to CoreAudio: emit explicit silence.
                AudioEnginePlayer.fillSilence(ioData)
                isSilence.pointee = true
                return noErr
            }
            if !renderState.audioPlayerShouldInputData(ioData: ioData, numberOfFrames: frameCount) {
                isSilence.pointee = true
            }
            return noErr
        }
        newSourceNode.volume = desiredVolume
        sourceNode = newSourceNode
        KSLog("[audio] new sourceNode inputFormat: \(newSourceNode.inputFormat(forBus: 0))")
        renderState.setFormat(audioFormat)
        engine.attach(newSourceNode)
        timePitch.bypass = abs(timePitch.rate - 1.0) < 0.001
        rebuildOutputGraph()
    }

    /// Do not connect or start the graph while the route reports 0 Hz or 0 channels.
    private func connectMainMixerToOutput(fallbackFormat: AVAudioFormat?) -> Bool {
        let outputNode = engine.outputNode
        let outputFormat = outputNode.outputFormat(forBus: 0)
        guard outputFormat.sampleRate > 0, outputFormat.channelCount > 0 else { return false }
        let connectionFormat: AVAudioFormat
        if let fallbackFormat, fallbackFormat.channelCount > 2, fallbackFormat.sampleRate == outputFormat.sampleRate {
            connectionFormat = fallbackFormat
        } else {
            connectionFormat = outputFormat
        }
        engine.connect(engine.mainMixerNode, to: outputNode, format: connectionFormat)
        return true
    }

    private func scheduleOutputRebuild() {
        guard isPlayingDesired, pendingOutputRebuild == nil,
              outputRebuildAttempts < AudioEnginePlayer.maxOutputRebuildAttempts
        else { return }
        outputRebuildAttempts += 1
        outputRebuildGeneration &+= 1
        let generation = outputRebuildGeneration
        let work = DispatchWorkItem { [weak self] in
            self?.rebuildAfterOutputFormatChange(retryGeneration: generation)
        }
        pendingOutputRebuild = work
        DispatchQueue.main.asyncAfter(deadline: .now() + AudioEnginePlayer.outputRebuildRetryDelay, execute: work)
    }

    private func rebuildAfterOutputFormatChange(retryGeneration: UInt64? = nil, configurationGeneration: UInt64? = nil) {
        engineLock.lock()
        defer { engineLock.unlock() }
        guard !renderState.shuttingDown else { return }
        if let configurationGeneration, configurationGeneration != self.configurationGeneration { return }
        if let retryGeneration {
            guard pendingOutputRebuild != nil, outputRebuildGeneration == retryGeneration else { return }
            pendingOutputRebuild = nil
        }
        outputGraphNeedsRebuild = true
        guard isPlayingDesired else { return }
        engine.stop()
        engine.reset()
        rebuildOutputGraph()
    }

    private func rebuildOutputGraph() {
        let outputNode = engine.outputNode
        if renderNotifyRegistration?.unit != outputNode.audioUnit {
            removeRenderNotify()
            addRenderNotify(outputNode: outputNode)
        }
        guard connectMainMixerToOutput(fallbackFormat: sourceNodeAudioFormat) else {
            outputGraphNeedsRebuild = true
            scheduleOutputRebuild()
            return
        }
        pendingOutputRebuild?.cancel()
        pendingOutputRebuild = nil
        outputRebuildAttempts = 0
        outputGraphNeedsRebuild = false
        if let sourceNode, let sourceNodeAudioFormat {
            engine.connect(nodes: [sourceNode] + audioNodes(), format: sourceNodeAudioFormat)
        }
        engine.prepare()
        refreshOutputLatency()
        if isPlayingDesired {
            startEngine()
        }
    }

    private func currentOutputLatency() -> TimeInterval {
        #if os(macOS)
        let deviceLatency = engine.outputNode.presentationLatency
        #else
        // 这个要在主线程执行，如果在音频的线程，那就会有中断杂音
        let deviceLatency = AVAudioSession.sharedInstance().outputLatency
        #endif
        let pitchLatency = timePitch.bypass ? 0 : timePitch.auAudioUnit.latency
        return deviceLatency + pitchLatency
    }

    private func refreshOutputLatency() {
        renderState.updateLatency(currentOutputLatency())
    }

    private static func fillSilence(_ ioData: UnsafeMutableAudioBufferListPointer) {
        for buffer in ioData {
            if let destination = buffer.mData, buffer.mDataByteSize > 0 {
                memset(destination, 0, Int(buffer.mDataByteSize))
            }
        }
    }

    func audioNodes() -> [AVAudioNode] {
        [timePitch, engine.mainMixerNode]
    }

    public func play() {
        engineLock.lock()
        defer { engineLock.unlock() }
        guard !renderState.shuttingDown else { return }
        isPlayingDesired = true
        guard sourceNode != nil, !engine.isRunning else { return }
        if outputGraphNeedsRebuild || pendingOutputRebuild != nil || outputRebuildAttempts != 0 {
            engine.stop()
            engine.reset()
            rebuildOutputGraph()
        } else {
            let format = engine.outputNode.outputFormat(forBus: 0)
            guard format.sampleRate > 0, format.channelCount > 0 else {
                outputGraphNeedsRebuild = true
                scheduleOutputRebuild()
                return
            }
            startEngine()
        }
    }

    private func startEngine() {
        do {
            try engine.start()
        } catch {
            KSLog(error)
        }
    }

    public func pause() {
        engineLock.lock()
        defer { engineLock.unlock() }
        isPlayingDesired = false
        pendingOutputRebuild?.cancel()
        pendingOutputRebuild = nil
        outputRebuildAttempts = 0
        if engine.isRunning {
            engine.pause()
        }
    }

    public func flush() {
        engineLock.lock()
        defer { engineLock.unlock() }
        guard !renderState.shuttingDown else { return }
        timePitch.reset()
        renderState.flush(latency: currentOutputLatency())
    }

    private static let renderNotifyCallback: AURenderCallback = { refCon, ioActionFlags, inTimeStamp, _, _, _ in
        guard ioActionFlags.pointee.contains(.unitRenderAction_PostRender) else {
            return noErr
        }
        let renderState = Unmanaged<AudioEngineRenderState>.fromOpaque(refCon).takeUnretainedValue()
        renderState.audioPlayerDidRenderSample(sampleTimestamp: inTimeStamp.pointee)
        return noErr
    }

    private func addRenderNotify(outputNode: AVAudioOutputNode) {
        guard let unit = outputNode.audioUnit,
              AudioUnitAddRenderNotify(unit, AudioEnginePlayer.renderNotifyCallback, Unmanaged.passUnretained(renderState).toOpaque()) == noErr
        else { return }
        renderNotifyRegistration = (outputNode, unit)
    }

    /// Symmetric with `addRenderNotify`; always targets the unit the callback was
    /// registered on. Idempotent so `rebuildOutputGraph`, `shutdown()`
    /// and `deinit` can all call it.
    private func removeRenderNotify() {
        guard let registration = renderNotifyRegistration else { return }
        AudioUnitRemoveRenderNotify(registration.unit, AudioEnginePlayer.renderNotifyCallback, Unmanaged.passUnretained(renderState).toOpaque())
        renderNotifyRegistration = nil
    }

}

// Render callbacks share this state without retaining the player. Releasing the
// last player reference can therefore stop the engine without running its deinit
// on the render thread.
final class AudioEngineRenderState {
    private let renderLock: UnsafeMutablePointer<os_unfair_lock> = {
        let lock = UnsafeMutablePointer<os_unfair_lock>.allocate(capacity: 1)
        lock.initialize(to: os_unfair_lock())
        return lock
    }()
    private var isShuttingDown = false
    private var sampleSize = UInt32(MemoryLayout<Float>.size)
    private var cachedSampleRate: Double = 0
    private var cachedChannelCount: AVAudioChannelCount = 0
    private var cachedCommonFormat: AVAudioCommonFormat = .otherFormat
    private var cachedIsInterleaved = false
    private var currentRenderReadOffset: UInt32 = 0
    private var renderGeneration: UInt64 = 0
    private var outputLatency: TimeInterval = 0
    private var pendingFormatPrepare = false
    private weak var source: OutputRenderSourceDelegate?
    private var currentRender: AudioFrame?
    // A short frame can be consumed and dequeued before the output unit's
    // post-render notification. Keep its clock sample until that notification.
    private var pendingClock: (frame: AudioFrame, readOffset: UInt32)?
    /// Software gain for the 100%-200% boost, applied to copied Float32 samples.
    private var softwareGain: Float = 1
    var prepareAudioFormat: ((AVAudioFormat, UInt64) -> Void)?

    deinit {
        renderLock.deinitialize(count: 1)
        renderLock.deallocate()
    }

    var renderSource: OutputRenderSourceDelegate? {
        get {
            os_unfair_lock_lock(renderLock)
            defer { os_unfair_lock_unlock(renderLock) }
            return source
        }
        set {
            os_unfair_lock_lock(renderLock)
            defer { os_unfair_lock_unlock(renderLock) }
            source = newValue
        }
    }

    var shuttingDown: Bool {
        os_unfair_lock_lock(renderLock)
        defer { os_unfair_lock_unlock(renderLock) }
        return isShuttingDown
    }

    func beginShutdown() -> Bool {
        os_unfair_lock_lock(renderLock)
        let wasShuttingDown = isShuttingDown
        isShuttingDown = true
        let oldRender = currentRender
        currentRender = nil
        pendingClock = nil
        currentRenderReadOffset = 0
        renderGeneration &+= 1
        pendingFormatPrepare = false
        os_unfair_lock_unlock(renderLock)
        withExtendedLifetime(oldRender) {}
        return !wasShuttingDown
    }

    func resumeAfterShutdown() {
        os_unfair_lock_lock(renderLock)
        isShuttingDown = false
        os_unfair_lock_unlock(renderLock)
    }

    func setFormat(_ format: AVAudioFormat) {
        os_unfair_lock_lock(renderLock)
        sampleSize = format.sampleSize
        cachedSampleRate = format.sampleRate
        cachedChannelCount = format.channelCount
        cachedCommonFormat = format.commonFormat
        cachedIsInterleaved = format.isInterleaved
        os_unfair_lock_unlock(renderLock)
    }

    func canPrepareFormat(generation: UInt64) -> Bool {
        os_unfair_lock_lock(renderLock)
        defer { os_unfair_lock_unlock(renderLock) }
        return !isShuttingDown && renderGeneration == generation
    }

    func finishPreparingFormat(generation: UInt64) {
        os_unfair_lock_lock(renderLock)
        if renderGeneration == generation {
            pendingFormatPrepare = false
        }
        os_unfair_lock_unlock(renderLock)
    }

    func updateLatency(_ latency: TimeInterval) {
        os_unfair_lock_lock(renderLock)
        outputLatency = latency
        os_unfair_lock_unlock(renderLock)
    }

    var currentSoftwareGain: Float {
        os_unfair_lock_lock(renderLock)
        defer { os_unfair_lock_unlock(renderLock) }
        return softwareGain
    }

    func setSoftwareGain(_ gain: Float) {
        os_unfair_lock_lock(renderLock)
        softwareGain = gain.isFinite ? max(1, min(2, gain)) : 1
        os_unfair_lock_unlock(renderLock)
    }

    func flush(latency: TimeInterval) {
        os_unfair_lock_lock(renderLock)
        let oldRender = currentRender
        currentRender = nil
        pendingClock = nil
        currentRenderReadOffset = 0
        renderGeneration &+= 1
        pendingFormatPrepare = false
        outputLatency = latency
        os_unfair_lock_unlock(renderLock)
        withExtendedLifetime(oldRender) {}
    }

    func audioPlayerShouldInputData(ioData: UnsafeMutableAudioBufferListPointer, numberOfFrames: UInt32) -> Bool {
        var ioDataWriteOffset: UInt64 = 0
        var numberOfSamples = numberOfFrames
        var didCopySamples = false
        while numberOfSamples > 0 {
            os_unfair_lock_lock(renderLock)
            guard !isShuttingDown else {
                os_unfair_lock_unlock(renderLock)
                break
            }
            var render = currentRender
            var readOffset = currentRenderReadOffset
            let expectedSampleRate = cachedSampleRate
            let expectedChannelCount = cachedChannelCount
            let expectedCommonFormat = cachedCommonFormat
            let expectedIsInterleaved = cachedIsInterleaved
            let expectedSampleSize = sampleSize
            let generation = renderGeneration
            let gain = softwareGain
            let renderSource = render == nil ? source : nil
            os_unfair_lock_unlock(renderLock)
            guard expectedSampleSize > 0 else { break }

            if render == nil {
                guard let next = renderSource?.getAudioOutputRender() else {
                    break
                }
                os_unfair_lock_lock(renderLock)
                // A seek can flush while the queue is returning a frame.
                guard !isShuttingDown, renderGeneration == generation else {
                    os_unfair_lock_unlock(renderLock)
                    break
                }
                if currentRender == nil {
                    currentRender = next
                    currentRenderReadOffset = 0
                    render = next
                    readOffset = 0
                } else {
                    render = currentRender
                    readOffset = currentRenderReadOffset
                }
                os_unfair_lock_unlock(renderLock)
            }
            guard let activeRender = render else {
                break
            }
            guard readOffset < activeRender.numberOfSamples else {
                os_unfair_lock_lock(renderLock)
                if currentRender === activeRender {
                    currentRender = nil
                    currentRenderReadOffset = 0
                }
                os_unfair_lock_unlock(renderLock)
                continue
            }
            if expectedSampleRate != activeRender.sampleRate
                || expectedChannelCount != activeRender.channelCount
                || expectedCommonFormat != activeRender.commonFormat
                || expectedIsInterleaved != activeRender.isInterleaved
            {
                os_unfair_lock_lock(renderLock)
                let shouldSchedule = !isShuttingDown && renderGeneration == generation && !pendingFormatPrepare
                if shouldSchedule { pendingFormatPrepare = true }
                os_unfair_lock_unlock(renderLock)
                if shouldSchedule {
                    let format = activeRender.audioFormat
                    DispatchQueue.main.async { [prepareAudioFormat] in
                        prepareAudioFormat?(format, generation)
                    }
                }
                break
            }
            let framesToCopy = min(numberOfSamples, activeRender.numberOfSamples - readOffset)
            let bytesToCopy = UInt64(framesToCopy) * UInt64(expectedSampleSize)
            let offset = UInt64(readOffset) * UInt64(expectedSampleSize)
            let sourceSize = UInt64(activeRender.dataSize)
            let readable = offset < sourceSize ? sourceSize - offset : 0
            for i in ioData.indices {
                let capacity = UInt64(ioData[i].mDataByteSize)
                guard ioDataWriteOffset < capacity, let destination = ioData[i].mData else { continue }
                let output = destination + Int(ioDataWriteOffset)
                let writable = Int(min(bytesToCopy, capacity - ioDataWriteOffset))
                var copied = 0
                if i < activeRender.data.count, let source = activeRender.data[i] {
                    // Copy whole samples. A truncated sample is silence.
                    let available = min(writable, Int(readable))
                    copied = available - available % Int(expectedSampleSize)
                    if copied > 0 {
                        output.copyMemory(from: source + Int(offset), byteCount: copied)
                        if gain > 1.0001, expectedCommonFormat == .pcmFormatFloat32 {
                            // Every plane (interleaved or not) is Float32; scale
                            // only the samples just copied, never the whole buffer.
                            let samples = output.assumingMemoryBound(to: Float.self)
                            let count = copied / MemoryLayout<Float>.size
                            for sampleIndex in 0..<count {
                                samples[sampleIndex] = softClipBoostSample(samples[sampleIndex] * gain)
                            }
                        }
                        didCopySamples = true
                    }
                }
                if copied < writable {
                    memset(output + copied, 0, writable - copied)
                }
            }
            numberOfSamples -= framesToCopy
            ioDataWriteOffset += bytesToCopy
            let newReadOffset = readOffset + framesToCopy
            os_unfair_lock_lock(renderLock)
            if currentRender === activeRender {
                currentRenderReadOffset = newReadOffset
                pendingClock = (activeRender, newReadOffset)
            }
            os_unfair_lock_unlock(renderLock)
        }
        for i in ioData.indices {
            let capacity = UInt64(ioData[i].mDataByteSize)
            guard ioDataWriteOffset < capacity, let destination = ioData[i].mData else { continue }
            memset(destination + Int(ioDataWriteOffset), 0, Int(capacity - ioDataWriteOffset))
        }
        return didCopySamples
    }

    func audioPlayerDidRenderSample(sampleTimestamp _: AudioTimeStamp) {
        os_unfair_lock_lock(renderLock)
        guard !isShuttingDown else {
            os_unfair_lock_unlock(renderLock)
            return
        }
        let sample = pendingClock
        pendingClock = nil
        let renderSource = source
        let latency = outputLatency
        os_unfair_lock_unlock(renderLock)
        if let (render, readOffset) = sample, let currentPreparePosition = render.timestamp(afterReading: readOffset) {
            var time = render.presentationTime(for: currentPreparePosition)
            // Zero/negative PTS are valid stream starts; an invalid conversion
            // is the only "no clock yet" signal.
            if time.isNumeric {
                if latency != 0 {
                    /// AVSampleBufferAudioRenderer不需要处理outputLatency。其他音频输出的都要处理。
                    /// 没有蓝牙的话，outputLatency为0.015，有蓝牙耳机的话为0.176
                    time = time - CMTime(seconds: latency, preferredTimescale: time.timescale)
                }
                renderSource?.setAudio(time: time, position: render.position)
            }
        }
    }
}

/// softClipBoostSample keeps the 200% software boost from clipping: samples
/// below 0.95 pass through, louder peaks bend toward 1.0 with tanh.
@inline(__always)
func softClipBoostSample(_ value: Float) -> Float {
    guard !value.isNaN else { return 0 }
    let magnitude = abs(value)
    guard magnitude > 0.95 else { return value }
    let clipped = 0.95 + 0.05 * tanh((magnitude - 0.95) / 0.05)
    return value < 0 ? -clipped : clipped
}

extension AVAudioEngine {
    func connect(nodes: [AVAudioNode], format: AVAudioFormat?) {
        if nodes.count < 2 {
            return
        }
        for i in 0 ..< nodes.count - 1 {
            connect(nodes[i], to: nodes[i + 1], format: format)
        }
    }
}
