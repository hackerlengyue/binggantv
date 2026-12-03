//
//  AudioUnitPlayer.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/16.
//

import AudioToolbox
import AVFAudio
import CoreAudio
import os

public final class AudioUnitPlayer: AudioOutput {
    private struct RenderState {
        weak var source: OutputRenderSourceDelegate?
        var frame: AudioFrame?
        var readOffset: UInt32 = 0
        var format: AVAudioFormat?
        var sampleSize: UInt32 = 0
        var volume: Float = 1
        var pendingClock: (frame: AudioFrame, offset: UInt32)?
        var isMuted = false
        var outputLatency: TimeInterval = 0
        var generation: UInt64 = 0
        var pendingFormatChange = false
    }

    // CoreAudio calls may wait for the render thread. Only control operations
    // take this lock, and none hold the render-state lock while calling CoreAudio.
    private let controlLock = NSLock()
    private let renderState = OSAllocatedUnfairLock(initialState: RenderState())
    private var audioUnitForOutput: AudioUnit?
    private var isPlaying = false
    private var isInitialized = false

    public var renderSource: OutputRenderSourceDelegate? {
        get { renderState.withLock { $0.source } }
        set { renderState.withLock { $0.source = newValue } }
    }

    public func play() {
        controlLock.lock()
        defer { controlLock.unlock() }
        guard let unit = audioUnitForOutput else { return }
        startOutput(unit)
    }

    public func pause() {
        controlLock.lock()
        defer { controlLock.unlock() }
        guard let unit = audioUnitForOutput else { return }
        _ = stopOutput(unit)
    }

    public var playbackRate: Float = 1
    public var volume: Float {
        get { renderState.withLock { $0.volume } }
        set { renderState.withLock { $0.volume = min(1, max(0, newValue)) } }
    }
    public var isMuted: Bool {
        get { renderState.withLock { $0.isMuted } }
        set { renderState.withLock { $0.isMuted = newValue } }
    }

    public convenience init() {
        self.init(findOutputComponent: { AudioComponentFindNext(nil, &$0) })
    }

    init(findOutputComponent: (inout AudioComponentDescription) -> AudioComponent?) {
        var descriptionForOutput = AudioComponentDescription()
        descriptionForOutput.componentType = kAudioUnitType_Output
        descriptionForOutput.componentManufacturer = kAudioUnitManufacturer_Apple
        #if os(macOS)
        descriptionForOutput.componentSubType = kAudioUnitSubType_HALOutput
        #else
        descriptionForOutput.componentSubType = kAudioUnitSubType_RemoteIO
        refreshOutputLatency()
        #endif
        var instance: AudioUnit?
        guard let component = findOutputComponent(&descriptionForOutput),
              AudioComponentInstanceNew(component, &instance) == noErr,
              let unit = instance else { return }
        audioUnitForOutput = unit
        var value = UInt32(1)
        AudioUnitSetProperty(unit,
                             kAudioOutputUnitProperty_EnableIO,
                             kAudioUnitScope_Output, 0,
                             &value,
                             UInt32(MemoryLayout<UInt32>.size))
        addRenderNotify(audioUnit: unit)
    }

    public func prepare(audioFormat: AVAudioFormat) {
        prepare(audioFormat: audioFormat, generation: nil)
    }

    private func prepare(audioFormat: AVAudioFormat, generation: UInt64?) {
        controlLock.lock()
        defer { controlLock.unlock() }
        let needsFormat = renderState.withLock { state in
            if let generation, state.generation != generation { return false }
            state.pendingFormatChange = false
            return state.format != audioFormat
        }
        guard needsFormat, let unit = audioUnitForOutput else { return }

        let resume = isPlaying
        guard stopOutput(unit) else { return }
        if isInitialized {
            guard AudioUnitUninitialize(unit) == noErr else {
                if resume { startOutput(unit) }
                return
            }
            isInitialized = false
        }
        resetRender(preservingFrameWithFormat: audioFormat)
        renderState.withLock { state in
            state.format = nil
            state.sampleSize = 0
        }
        #if !os(macOS)
        try? AVAudioSession.sharedInstance().setPreferredOutputNumberOfChannels(Int(audioFormat.channelCount))
        KSLog("[audio] set preferredOutputNumberOfChannels: \(audioFormat.channelCount)")
        #endif
        var description = audioFormat.formatDescription.audioStreamBasicDescription
        guard AudioUnitSetProperty(unit,
                                   kAudioUnitProperty_StreamFormat,
                                   kAudioUnitScope_Input, 0,
                                   &description,
                                   UInt32(MemoryLayout<AudioStreamBasicDescription>.size)) == noErr else {
            return
        }
        if let channelLayout = audioFormat.channelLayout {
            AudioUnitSetProperty(unit,
                                 kAudioUnitProperty_AudioChannelLayout,
                                 kAudioUnitScope_Input, 0,
                                 channelLayout.layout,
                                 UInt32(MemoryLayout<AudioChannelLayout>.size))
            withExtendedLifetime(channelLayout) {}
        }
        var inputCallbackStruct = renderCallbackStruct()
        guard AudioUnitSetProperty(unit,
                                   kAudioUnitProperty_SetRenderCallback,
                                   kAudioUnitScope_Input, 0,
                                   &inputCallbackStruct,
                                   UInt32(MemoryLayout<AURenderCallbackStruct>.size)) == noErr,
              AudioUnitInitialize(unit) == noErr else { return }
        isInitialized = true
        renderState.withLock { state in
            state.format = audioFormat
            state.sampleSize = audioFormat.sampleSize
        }
        if resume { startOutput(unit) }
    }

    public func flush() {
        controlLock.lock()
        defer { controlLock.unlock() }
        guard let unit = audioUnitForOutput else { return }
        let resume = isPlaying
        guard stopOutput(unit) else { return }
        resetRender()
        #if !os(macOS)
        refreshOutputLatency()
        #endif
        if resume { startOutput(unit) }
    }

    private func startOutput(_ unit: AudioUnit) {
        if isInitialized, !isPlaying {
            isPlaying = AudioOutputUnitStart(unit) == noErr
        }
    }

    private func stopOutput(_ unit: AudioUnit) -> Bool {
        guard isPlaying else { return true }
        guard AudioOutputUnitStop(unit) == noErr else { return false }
        isPlaying = false
        return true
    }

    private func resetRender(preservingFrameWithFormat format: AVAudioFormat? = nil) {
        let previousFrame = renderState.withLock { state in
            let previousFrame = state.frame
            if format == nil || previousFrame?.audioFormat != format {
                state.frame = nil
                state.readOffset = 0
            }
            state.pendingClock = nil
            state.generation &+= 1
            state.pendingFormatChange = false
            return previousFrame
        }
        withExtendedLifetime(previousFrame) {}
    }

    #if !os(macOS)
    private func refreshOutputLatency() {
        let latency = AVAudioSession.sharedInstance().outputLatency
        renderState.withLock { $0.outputLatency = latency }
    }
    #endif

    deinit {
        // The render callback and the post-render notify both reference `self`
        // unretained from realtime threads. Removing them, stopping the unit and
        // disposing of it before this object's memory is freed keeps a render
        // pass from calling into a deallocated player.
        guard let unit = audioUnitForOutput else { return }
        AudioOutputUnitStop(unit)
        AudioUnitRemoveRenderNotify(unit, AudioUnitPlayer.renderNotifyProc, Unmanaged.passUnretained(self).toOpaque())
        var renderCallback = AURenderCallbackStruct()
        AudioUnitSetProperty(unit,
                             kAudioUnitProperty_SetRenderCallback,
                             kAudioUnitScope_Input, 0,
                             &renderCallback,
                             UInt32(MemoryLayout<AURenderCallbackStruct>.size))
        AudioUnitUninitialize(unit)
        AudioComponentInstanceDispose(unit)
    }
}

extension AudioUnitPlayer {
    private static let renderNotifyProc: AURenderCallback = { refCon, ioActionFlags, inTimeStamp, _, _, _ in
        let `self` = Unmanaged<AudioUnitPlayer>.fromOpaque(refCon).takeUnretainedValue()
        if ioActionFlags.pointee.contains(.unitRenderAction_PostRender) {
            autoreleasepool {
                self.audioPlayerDidRenderSample(sampleTimestamp: inTimeStamp.pointee)
            }
        }
        return noErr
    }

    private func renderCallbackStruct() -> AURenderCallbackStruct {
        var inputCallbackStruct = AURenderCallbackStruct()
        inputCallbackStruct.inputProcRefCon = Unmanaged.passUnretained(self).toOpaque()
        inputCallbackStruct.inputProc = { refCon, _, _, _, inNumberFrames, ioData in
            guard let ioData else {
                return noErr
            }
            let `self` = Unmanaged<AudioUnitPlayer>.fromOpaque(refCon).takeUnretainedValue()
            self.audioPlayerShouldInputData(ioData: UnsafeMutableAudioBufferListPointer(ioData), numberOfFrames: inNumberFrames)
            return noErr
        }
        return inputCallbackStruct
    }

    private func addRenderNotify(audioUnit: AudioUnit) {
        AudioUnitAddRenderNotify(audioUnit, AudioUnitPlayer.renderNotifyProc, Unmanaged.passUnretained(self).toOpaque())
    }

    func audioPlayerShouldInputData(ioData: UnsafeMutableAudioBufferListPointer, numberOfFrames: UInt32) {
        // Pulling a frame can enter the decoder, so use a snapshot and publish
        // the new cursor only if a format change or flush hasn't invalidated it.
        var render = renderState.withLock { $0 }
        var ioDataWriteOffset: UInt64 = 0
        var samplesLeft = numberOfFrames
        var pendingClock: (frame: AudioFrame, offset: UInt32)?
        var newFormat: AVAudioFormat?
        while samplesLeft > 0 {
            if render.frame == nil {
                render.frame = render.source?.getAudioOutputRender()
                render.readOffset = 0
            }
            guard let frame = render.frame else { break }
            guard render.readOffset < frame.numberOfSamples else {
                render.frame = nil
                continue
            }
            guard render.format == frame.audioFormat else {
                newFormat = frame.audioFormat
                break
            }

            let framesToCopy = min(samplesLeft, frame.numberOfSamples - render.readOffset)
            let bytesToCopy = UInt64(framesToCopy) * UInt64(render.sampleSize)
            let offset = UInt64(render.readOffset) * UInt64(render.sampleSize)
            let sourceSize = UInt64(frame.dataSize)
            let readable = offset < sourceSize ? sourceSize - offset : 0
            for i in ioData.indices {
                let capacity = UInt64(ioData[i].mDataByteSize)
                guard ioDataWriteOffset < capacity, let destination = ioData[i].mData else { continue }
                let output = destination + Int(ioDataWriteOffset)
                let writable = Int(min(bytesToCopy, capacity - ioDataWriteOffset))
                var copied = 0
                if !render.isMuted, render.volume > 0, readable > 0, i < frame.data.count, let source = frame.data[i] {
                    copied = min(writable, Int(readable))
                    output.copyMemory(from: source + Int(offset), byteCount: copied)
                    if render.volume != 1 {
                        Self.applyGain(render.volume, to: output, byteCount: copied, format: frame.commonFormat)
                    }
                }
                if copied < writable {
                    memset(output + copied, 0, writable - copied)
                }
            }
            samplesLeft -= framesToCopy
            ioDataWriteOffset += bytesToCopy
            render.readOffset += framesToCopy
            pendingClock = (frame, render.readOffset)
        }
        for i in ioData.indices {
            let capacity = UInt64(ioData[i].mDataByteSize)
            guard ioDataWriteOffset < capacity, let destination = ioData[i].mData else { continue }
            memset(destination + Int(ioDataWriteOffset), 0, Int(capacity - ioDataWriteOffset))
        }

        let generation = render.generation
        let frame = render.frame
        let readOffset = render.readOffset
        let hasNewFormat = newFormat != nil
        let shouldPrepare = renderState.withLock { [pendingClock] state in
            guard state.generation == generation else { return false }
            state.pendingClock = pendingClock
            state.frame = frame
            state.readOffset = readOffset
            guard hasNewFormat, !state.pendingFormatChange else { return false }
            state.pendingFormatChange = true
            return true
        }
        if shouldPrepare, let newFormat {
            DispatchQueue.main.async { [weak self] in
                self?.prepare(audioFormat: newFormat, generation: generation)
            }
        }
    }

    private static func applyGain(_ gain: Float, to output: UnsafeMutableRawPointer, byteCount: Int, format: AVAudioCommonFormat) {
        func scale<T>(_ type: T.Type, by transform: (T) -> T) {
            let samples = output.assumingMemoryBound(to: type)
            let count = byteCount / MemoryLayout<T>.stride
            for index in 0 ..< count {
                samples[index] = transform(samples[index])
            }
            let completeBytes = count * MemoryLayout<T>.stride
            if completeBytes < byteCount {
                memset(output + completeBytes, 0, byteCount - completeBytes)
            }
        }
        switch format {
        case .pcmFormatFloat32: scale(Float.self) { $0 * gain }
        case .pcmFormatFloat64: scale(Double.self) { $0 * Double(gain) }
        case .pcmFormatInt16: scale(Int16.self) { Int16(Float($0) * gain) }
        case .pcmFormatInt32: scale(Int32.self) { Int32(Double($0) * Double(gain)) }
        default: memset(output, 0, byteCount)
        }
    }

    func audioPlayerDidRenderSample(sampleTimestamp _: AudioTimeStamp) {
        let (clock, latency, source) = renderState.withLock { state in
            defer { state.pendingClock = nil }
            return (state.pendingClock, state.outputLatency, state.source)
        }
        if let (frame, offset) = clock, let position = frame.timestamp(afterReading: offset) {
            var time = frame.presentationTime(for: position)
            // Negative and zero PTS values are valid stream starts; only an
            // invalid/indefinite conversion means there is no clock yet.
            guard time.isNumeric else { return }
            if latency != 0 {
                time = time - CMTime(seconds: latency, preferredTimescale: time.timescale)
            }
            source?.setAudio(time: time, position: frame.position)
        }
    }
}
