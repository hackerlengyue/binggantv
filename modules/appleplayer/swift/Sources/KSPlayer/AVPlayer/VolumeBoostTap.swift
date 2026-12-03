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

/// BoostState is shared with the tap's C callbacks. It is retained by the tap
/// (in its init callback) and by VolumeBoostTap, so a callback can never see a
/// deallocated gain store.
final class VolumeBoostGain {
    private let storage: OpaquePointer

    init?() {
        guard let storage = audio_gain_create(Float(1).bitPattern) else { return nil }
        self.storage = storage
    }

    deinit { audio_gain_destroy(storage) }

    var value: Float {
        get { Float(bitPattern: audio_gain_load(storage)) }
        set {
            let gain: Float = newValue.isFinite ? max(1, min(2, newValue)) : 1
            audio_gain_store(storage, gain.bitPattern)
        }
    }
}

final class VolumeBoostState {
    private let gain: VolumeBoostGain
    // The tap calls prepare before processing and unprepare after processing.
    // Only this tap's callbacks read or write the format.
    private var isFloat32 = false

    init(gain: VolumeBoostGain) { self.gain = gain }

    func setFormat(_ format: AudioStreamBasicDescription) {
        isFloat32 = format.mFormatID == kAudioFormatLinearPCM
            && (format.mFormatFlags & kAudioFormatFlagIsFloat) != 0
            && (format.mFormatFlags & kAudioFormatFlagIsPacked) != 0
            && (format.mFormatFlags & kAudioFormatFlagIsBigEndian) == 0
            && format.mBitsPerChannel == 32
    }

    /// apply scales every Float32 sample in the buffer list by the current
    /// gain. Buffers of other formats are left untouched rather than misread.
    func apply(to bufferList: UnsafeMutablePointer<AudioBufferList>, frames: Int) {
        let gain = gain.value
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

/// Each track owns a tap with its own prepared format and shared atomic gain.
final class VolumeBoostTap {
    let audioTap: MTAudioProcessingTap

    init?(gain: VolumeBoostGain) {
        let state = VolumeBoostState(gain: gain)
        var callbacks = MTAudioProcessingTapCallbacks(
            version: kMTAudioProcessingTapCallbacksVersion_0,
            clientInfo: Unmanaged.passUnretained(state).toOpaque(),
            init: volumeBoostTapInit,
            finalize: volumeBoostTapFinalize,
            prepare: volumeBoostTapPrepare,
            unprepare: volumeBoostTapUnprepare,
            process: volumeBoostTapProcess
        )
        var tap: MTAudioProcessingTap?
        let status = withExtendedLifetime(state) {
            MTAudioProcessingTapCreate(
                kCFAllocatorDefault,
                &callbacks,
                kMTAudioProcessingTapCreationFlag_PostEffects,
                &tap
            )
        }
        guard status == noErr, let tap else { return nil }
        audioTap = tap
    }

}

private let volumeBoostTapInit: MTAudioProcessingTapInitCallback = { _, clientInfo, tapStorageOut in
    guard let clientInfo else { return }
    let retained = Unmanaged<VolumeBoostState>.fromOpaque(clientInfo).retain()
    tapStorageOut.pointee = retained.toOpaque()
}

private let volumeBoostTapFinalize: MTAudioProcessingTapFinalizeCallback = { tap in
    let storage = MTAudioProcessingTapGetStorage(tap)
    Unmanaged<VolumeBoostState>.fromOpaque(storage).release()
}

private let volumeBoostTapPrepare: MTAudioProcessingTapPrepareCallback = { tap, _, processingFormat in
    let storage = MTAudioProcessingTapGetStorage(tap)
    let state = Unmanaged<VolumeBoostState>.fromOpaque(storage).takeUnretainedValue()
    state.setFormat(processingFormat.pointee)
}

private let volumeBoostTapUnprepare: MTAudioProcessingTapUnprepareCallback = { _ in }

private let volumeBoostTapProcess: MTAudioProcessingTapProcessCallback = {
    tap, numberFrames, _, bufferListInOut, numberFramesOut, flagsOut in
    let storage = MTAudioProcessingTapGetStorage(tap)
    let state = Unmanaged<VolumeBoostState>.fromOpaque(storage).takeUnretainedValue()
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
    state.apply(to: bufferListInOut, frames: Int(numberFramesOut.pointee))
}
