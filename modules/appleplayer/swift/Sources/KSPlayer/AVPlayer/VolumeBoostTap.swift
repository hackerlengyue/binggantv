//
//  VolumeBoostTap.swift
//  KSPlayer
//
//  Software gain for the player's 100%-200% volume boost on progressive and
//  local media. Apple HLS on AVPlayer bypasses MTAudioProcessingTap, so the
//  caller installs no tap there and reports VolumeBoostSupported = false.
//

import AVFoundation
import Foundation
import os

/// BoostState is shared with the tap's C callbacks. It is retained by the tap
/// (in its init callback) and by VolumeBoostTap, so a callback can never see a
/// deallocated gain store.
private final class VolumeBoostState {
    private struct Settings {
        var gain: Float = 1
        var isFloat32: Bool = false
    }

    private let lock = OSAllocatedUnfairLock(initialState: Settings())

    init(gain: Float) {
        lock.withLock { $0.gain = max(1, min(2, gain)) }
    }

    var gain: Float {
        get { lock.withLock { $0.gain } }
        set { lock.withLock { $0.gain = max(1, min(2, newValue)) } }
    }

    func setFormat(_ format: AudioStreamBasicDescription) {
        let isFloat32 = (format.mFormatFlags & kAudioFormatFlagIsFloat) != 0
            && format.mBitsPerChannel == 32
        lock.withLock { $0.isFloat32 = isFloat32 }
    }

    /// apply scales every Float32 sample in the buffer list by the current
    /// gain. Buffers of other formats are left untouched rather than misread.
    func apply(to bufferList: UnsafeMutablePointer<AudioBufferList>) {
        let settings = lock.withLock { $0 }
        guard settings.gain > 1.0001, settings.isFloat32 else { return }
        let buffers = UnsafeMutableAudioBufferListPointer(bufferList)
        for buffer in buffers {
            guard let data = buffer.mData else { continue }
            let count = Int(buffer.mDataByteSize) / MemoryLayout<Float>.size
            guard count > 0 else { continue }
            let samples = data.assumingMemoryBound(to: Float.self)
            for index in 0..<count {
                samples[index] = VolumeBoostTap.softClip(samples[index] * settings.gain)
            }
        }
    }
}

/// VolumeBoostTap owns one MTAudioProcessingTap and its gain store. Install
/// `audioTap` on an AVMutableAudioMixInputParameters per audio track.
final class VolumeBoostTap {
    let audioTap: MTAudioProcessingTap?
    private let state: VolumeBoostState

    init?(gain: Float) {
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
        let status = MTAudioProcessingTapCreate(
            kCFAllocatorDefault,
            &callbacks,
            kMTAudioProcessingTapCreationFlag_PostEffects,
            &tap
        )
        guard status == noErr, let tap else { return nil }
        self.state = state
        audioTap = tap
    }

    var gain: Float {
        get { state.gain }
        set { state.gain = newValue }
    }

    /// softClip leaves samples below 0.95 untouched and bends louder peaks
    /// toward 1.0, so a 200% boost adds loudness without hard digital clipping.
    @inline(__always)
    fileprivate static func softClip(_ value: Float) -> Float {
        let magnitude = abs(value)
        guard magnitude > 0.95 else { return value }
        let clipped = 0.95 + 0.05 * tanh((magnitude - 0.95) / 0.05)
        return value < 0 ? -clipped : clipped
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
    guard status == noErr else { return }
    state.apply(to: bufferListInOut)
}
