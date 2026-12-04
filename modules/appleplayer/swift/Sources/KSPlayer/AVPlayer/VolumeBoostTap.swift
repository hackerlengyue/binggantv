//
//  VolumeBoostTap.swift
//  KSPlayer
//
//  Software gain for the player's 100%-200% volume boost on progressive and
//  local media. Apple HLS on AVPlayer bypasses MTAudioProcessingTap, so the
//  caller installs no tap there and reports VolumeBoostSupported = false.
//

import AudioGainAtomic
import AVFoundation
import Foundation

/// Each tap retains this owner until its finalize callback releases it.
final class VolumeBoostGain {
    fileprivate let atomicPtr: OpaquePointer

    init?() {
        guard let atomicPtr = audio_gain_create(Float(1).bitPattern) else { return nil }
        self.atomicPtr = atomicPtr
    }

    deinit { audio_gain_destroy(atomicPtr) }

    var value: Float {
        get { Float(bitPattern: audio_gain_load(atomicPtr)) }
        set {
            let gain: Float = newValue.isFinite ? max(1, min(2, newValue)) : 1
            audio_gain_store(atomicPtr, gain.bitPattern)
        }
    }
}

struct TapStorage {
    let atomicPtr: OpaquePointer
    // Only finalize uses this retained reference. The process callback works
    // entirely with trivial storage on the real-time thread.
    let retainedGain: UnsafeMutableRawPointer
    // The tap calls prepare before processing and unprepare after processing.
    // Only this tap's callbacks read or write the format.
    private var isFloat32 = false

    init(gain: VolumeBoostGain) {
        atomicPtr = gain.atomicPtr
        retainedGain = Unmanaged.passRetained(gain).toOpaque()
    }

    mutating func setFormat(_ format: AudioStreamBasicDescription) {
        isFloat32 = format.mFormatID == kAudioFormatLinearPCM
            && (format.mFormatFlags & kAudioFormatFlagIsFloat) != 0
            && (format.mFormatFlags & kAudioFormatFlagIsPacked) != 0
            && (format.mFormatFlags & kAudioFormatFlagIsBigEndian) == 0
            && format.mBitsPerChannel == 32
    }

    /// apply scales every Float32 sample in the buffer list by the current
    /// gain. Buffers of other formats are left untouched rather than misread.
    func apply(to bufferList: UnsafeMutablePointer<AudioBufferList>, frames: Int) {
        let gain = Float(bitPattern: audio_gain_load(atomicPtr))
        guard frames > 0, gain > 1.0001, isFloat32 else { return }
        let buffers = UnsafeMutableAudioBufferListPointer(bufferList)
        for buffer in buffers {
            guard let data = buffer.mData else { continue }
            let channels = Int(buffer.mNumberChannels)
            guard channels > 0 else { continue }
            let capacity = Int(buffer.mDataByteSize) / MemoryLayout<Float>.size
            let count = min(frames, capacity / channels) * channels
            let samples = data.assumingMemoryBound(to: Float.self)
            for index in 0..<count {
                samples[index] = softClipBoostSample(samples[index] * gain)
            }
        }
    }
}

/// Compatibility overloads bridging macOS 15 (`Unmanaged<MTAudioProcessingTap>?`)
/// and macOS 26+ (`MTAudioProcessingTap?`) SDK annotations for `MTAudioProcessingTapCreate`.
private func createAudioProcessingTap(
    _ callbacks: inout MTAudioProcessingTapCallbacks,
    _ create: (CFAllocator?, UnsafePointer<MTAudioProcessingTapCallbacks>, MTAudioProcessingTapCreationFlags, UnsafeMutablePointer<MTAudioProcessingTap?>) -> OSStatus
) -> MTAudioProcessingTap? {
    var tap: MTAudioProcessingTap?
    let status = create(kCFAllocatorDefault, &callbacks, kMTAudioProcessingTapCreationFlag_PostEffects, &tap)
    return status == noErr ? tap : nil
}

private func createAudioProcessingTap(
    _ callbacks: inout MTAudioProcessingTapCallbacks,
    _ create: (CFAllocator?, UnsafePointer<MTAudioProcessingTapCallbacks>, MTAudioProcessingTapCreationFlags, UnsafeMutablePointer<Unmanaged<MTAudioProcessingTap>?>) -> OSStatus
) -> MTAudioProcessingTap? {
    var tap: Unmanaged<MTAudioProcessingTap>?
    let status = create(kCFAllocatorDefault, &callbacks, kMTAudioProcessingTapCreationFlag_PostEffects, &tap)
    return status == noErr ? tap?.takeRetainedValue() : nil
}

/// Each track owns a tap with its own prepared format and shared atomic gain.
final class VolumeBoostTap {
    let audioTap: MTAudioProcessingTap

    init?(gain: VolumeBoostGain) {
        var callbacks = MTAudioProcessingTapCallbacks(
            version: kMTAudioProcessingTapCallbacksVersion_0,
            clientInfo: Unmanaged.passUnretained(gain).toOpaque(),
            init: volumeBoostTapInit,
            finalize: volumeBoostTapFinalize,
            prepare: volumeBoostTapPrepare,
            unprepare: volumeBoostTapUnprepare,
            process: volumeBoostTapProcess
        )
        let tap = withExtendedLifetime(gain) {
            createAudioProcessingTap(&callbacks, MTAudioProcessingTapCreate)
        }
        guard let tap else { return nil }
        audioTap = tap
    }
}

private let volumeBoostTapInit: MTAudioProcessingTapInitCallback = { _, clientInfo, tapStorageOut in
    guard let clientInfo else { return }
    let gain = Unmanaged<VolumeBoostGain>.fromOpaque(clientInfo).takeUnretainedValue()
    let storage = UnsafeMutablePointer<TapStorage>.allocate(capacity: 1)
    storage.initialize(to: TapStorage(gain: gain))
    tapStorageOut.pointee = UnsafeMutableRawPointer(storage)
}

private let volumeBoostTapFinalize: MTAudioProcessingTapFinalizeCallback = { tap in
    let storage = MTAudioProcessingTapGetStorage(tap).assumingMemoryBound(to: TapStorage.self)
    Unmanaged<VolumeBoostGain>.fromOpaque(storage.pointee.retainedGain).release()
    storage.deinitialize(count: 1)
    storage.deallocate()
}

private let volumeBoostTapPrepare: MTAudioProcessingTapPrepareCallback = { tap, _, processingFormat in
    let storage = MTAudioProcessingTapGetStorage(tap).assumingMemoryBound(to: TapStorage.self)
    storage.pointee.setFormat(processingFormat.pointee)
}

private let volumeBoostTapUnprepare: MTAudioProcessingTapUnprepareCallback = { _ in }

private let volumeBoostTapProcess: MTAudioProcessingTapProcessCallback = {
    tap, numberFrames, _, bufferListInOut, numberFramesOut, flagsOut in
    let storage = MTAudioProcessingTapGetStorage(tap).assumingMemoryBound(to: TapStorage.self)
    let status = MTAudioProcessingTapGetSourceAudio(
        tap,
        numberFrames,
        bufferListInOut,
        flagsOut,
        nil,
        numberFramesOut
    )
    guard status == noErr else {
        numberFramesOut.pointee = 0
        return
    }
    storage.pointee.apply(to: bufferListInOut, frames: Int(numberFramesOut.pointee))
}
