//
//  AudioGraphPlayer.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/16.
//

import AudioToolbox
import AVFAudio
import CoreAudio
import Foundation
import os

public final class AudioGraphPlayer: AudioOutput, AudioDynamicsProcessor {
    /// Resolved from the graph during `init`. The `AudioDynamicsProcessor`
    /// requirement is non-optional, so the getter is the only place that has to
    /// deal with a graph that failed to build: it traps only if dynamics
    /// processing is actually used on such a player, never during `init`,
    /// `prepare` or gain changes.
    private var dynamicsProcessorUnit: AudioUnit?

    public var audioUnitForDynamicsProcessor: AudioUnit {
        guard let dynamicsProcessorUnit else {
            fatalError("AudioGraphPlayer: the dynamics processor node is unavailable because the audio graph failed to build")
        }
        return dynamicsProcessorUnit
    }

    /// nil when Core Audio could not create the graph. Every lifecycle
    /// operation then degrades to a no-op instead of trapping.
    private var graph: AUGraph?
    private var audioUnitForMixer: AudioUnit?
    private var audioUnitForTimePitch: AudioUnit?
    private var audioUnitForOutput: AudioUnit?
    private var nodeForTimePitch = AUNode()
    private var nodeForDynamicsProcessor = AUNode()
    private var nodeForMixer = AUNode()
    private var nodeForOutput = AUNode()
    /// Everything the realtime callbacks read or write. The control thread
    /// (prepare/flush/teardown) replaces pieces of it, so the input callback
    /// works on a snapshot, pulls frames outside the lock, and publishes its
    /// cursor only if the generation is unchanged. `AUGraphStop` waits for the
    /// render callback, so nothing reached from that callback may take
    /// `lifecycleLock`; it takes only this lock.
    private struct RenderState {
        weak var source: OutputRenderSourceDelegate?
        var frame: AudioFrame?
        var readOffset: UInt32 = 0
        var format: AVAudioFormat?
        var sampleSize = UInt32(MemoryLayout<Float>.size)
        var pendingClock: (frame: AudioFrame, offset: UInt32)?
        var outputLatency = TimeInterval(0)
        var generation: UInt64 = 0
        var pendingFormatChange = false
    }

    private let renderState = OSAllocatedUnfairLock(initialState: RenderState())
    /// The volume and mute state the user asked for, kept apart from the
    /// mixer's single gain parameter. On macOS muting *is* gain 0, so the
    /// applied gain is derived as `isMuted ? 0 : volume`; reading `volume`
    /// back from the mixer would report 0 while muted and make the state
    /// unrecoverable. It lives outside `audioUnitForMixer` so a graph without
    /// a resolvable mixer still remembers what the user asked for.
    private struct GainState: Sendable {
        var volume: Float = 1.0
        var isMuted = false
    }

    // The requested gain lives in its own lock, and the `volume`/`isMuted`
    // getters read it without taking `lifecycleLock`: a render delegate may
    // read them while `pause()` holds the lifecycle lock inside `AUGraphStop`
    // (which waits for the render callback to return). Only setters take
    // `lifecycleLock`, to apply the gain to the mixer unit.
    private let gainState = OSAllocatedUnfairLock(initialState: GainState())
    /// The playback rate as last requested, in a lock of its own. The realtime
    /// render callback can reach `playbackRate` through its delegate while
    /// `pause()` holds `lifecycleLock` inside `AUGraphStop`, so the getter
    /// never takes the lifecycle lock. The setter is control-thread only and
    /// syncs the applied unit parameter back into this fast state.
    private let playbackRateState = OSAllocatedUnfairLock(initialState: Float(1.0))
    // Serializes graph lifecycle operations (`prepare`, `play`, `pause`,
    // teardown) with each other and with mixer gain changes. `AUGraphStop` and
    // `AUGraphUninitialize` wait for the render callback to return, so nothing
    // that callback can reach may take this lock: the render-thread-facing
    // getters use `gainState` and `playbackRateState` instead, and a format
    // change is handed to `prepare` through `DispatchQueue.main.async`.
    private let lifecycleLock = NSLock()
    /// Which inter-node connections currently exist. `AUGraphDisconnectNodeInput`
    /// fails on an edge that is already detached, so a rollback out of a
    /// partially connected graph must only detach edges that are still
    /// attached. Guarded by `lifecycleLock`.
    private struct GraphConnections {
        var timePitchToDynamics = false
        var dynamicsToMixer = false
        var mixerToOutput = false
        var allConnected: Bool {
            timePitchToDynamics && dynamicsToMixer && mixerToOutput
        }
    }

    /// Guarded by `lifecycleLock`.
    private var connections = GraphConnections()
    /// Test-only hook consulted before each inter-node reconnect; returning
    /// false simulates `AUGraphConnectNodeInput` failing. Guarded by
    /// `lifecycleLock`.
    private var connectFailureHookForTesting: ((Int) -> Bool)?
    /// Test-only one-shot: the next `AUGraphInitialize` reports failure.
    /// Guarded by `lifecycleLock`.
    private var failNextInitializeForTesting = false
    /// Test-only one-shot: the next mixer output format snapshot reports failure.
    /// Guarded by `lifecycleLock`.
    private var failNextMixerSnapshotForTesting = false
    /// Test-only hook wrapping the Core Audio rate readback after
    /// `AudioUnitSetParameter`; receives a closure that performs
    /// `AudioUnitGetParameter` so tests can pause before readback or return `nil`.
    /// Guarded by `lifecycleLock`.
    private var playbackRateReadbackHookForTesting: ((() -> Float?) -> Float?)?
    private var outputLatency: TimeInterval {
        get { renderState.withLock { $0.outputLatency } }
        set { renderState.withLock { $0.outputLatency = newValue } }
    }

    public var renderSource: OutputRenderSourceDelegate? {
        get { renderState.withLock { $0.source } }
        set {
            let droppedFrame = renderState.withLock { state -> AudioFrame? in
                let changed = state.source !== newValue
                state.source = newValue
                guard changed else { return nil }
                let previous = state.frame
                state.frame = nil
                state.readOffset = 0
                state.pendingClock = nil
                state.generation &+= 1
                state.pendingFormatChange = false
                return previous
            }
            withExtendedLifetime(droppedFrame) {}
        }
    }

    public func play() {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        playLocked()
    }

    public func pause() {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        pauseLocked()
    }

    private func playLocked() {
        guard let graph else { return }
        // A failed `prepare` leaves the graph uninitialized; starting it would
        // render with whatever formats happened to be left behind instead of
        // the published callback format.
        var initialized = DarwinBoolean(false)
        guard AUGraphIsInitialized(graph, &initialized) == noErr, initialized.boolValue else { return }
        let status = AUGraphStart(graph)
        if status != noErr {
            KSLog("[audio] AUGraphStart failed: \(status)")
        }
    }

    private func pauseLocked() {
        guard let graph else { return }
        let status = AUGraphStop(graph)
        if status != noErr {
            KSLog("[audio] AUGraphStop failed: \(status)")
        }
    }

    public var playbackRate: Float {
        get {
            // Never acquires `lifecycleLock`: a render delegate reads this
            // while `pause()` holds the lock waiting in `AUGraphStop`.
            playbackRateState.withLock { $0 }
        }
        set {
            guard newValue.isFinite else { return }
            lifecycleLock.lock()
            defer { lifecycleLock.unlock() }
            guard let unit = audioUnitForTimePitch else { return }
            // Only publish after Core Audio accepts the write and confirms the
            // applied readback under `lifecycleLock`, so a concurrent getter on
            // `playbackRateState` never reports a rate the unit has not applied.
            guard Self.checkStatus(AudioUnitSetParameter(unit, kNewTimePitchParam_Rate, kAudioUnitScope_Global, 0, newValue, 0),
                                   "AudioUnitSetParameter(TimePitch/rate)")
            else { return }
            let readUnitRate: () -> Float? = {
                var applied = AudioUnitParameterValue(0)
                guard AudioUnitGetParameter(unit, kNewTimePitchParam_Rate, kAudioUnitScope_Global, 0, &applied) == noErr else {
                    return nil
                }
                return applied
            }
            let confirmed: Float
            if let hook = playbackRateReadbackHookForTesting {
                guard let hooked = hook(readUnitRate) else { return }
                confirmed = hooked
            } else {
                guard let applied = readUnitRate() else { return }
                confirmed = applied
            }
            playbackRateState.withLock { $0 = confirmed }
        }
    }

    public var volume: Float {
        get {
            gainState.withLock { $0.volume }
        }
        set {
            // Never let a non-finite value reach CoreAudio, where it would
            // silence the mixer or poison its parameter. Only the lower bound
            // clamps: the mixer scales amplitude, so a finite boost above 1.0
            // (e.g. 2.0) is a working volume, not an invalid one.
            guard newValue.isFinite else { return }
            let volume = max(0, newValue)
            lifecycleLock.lock()
            defer { lifecycleLock.unlock() }
            let state = gainState.withLock { state -> GainState in
                state.volume = volume
                return state
            }
            applyGainLocked(state)
        }
    }

    public var isMuted: Bool {
        get {
            gainState.withLock { $0.isMuted }
        }
        set {
            lifecycleLock.lock()
            defer { lifecycleLock.unlock() }
            let state = gainState.withLock { state -> GainState in
                state.isMuted = newValue
                return state
            }
            applyGainLocked(state)
        }
    }

    /// The gain the mixer unit actually applies, read back from CoreAudio.
    /// Internal so the safety tests can prove mute/volume reach the audio unit.
    /// Returns 0 when the graph has no mixer, matching silence.
    var appliedMixerGain: Float {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        guard let mixer = audioUnitForMixer else { return 0 }
        var value = AudioUnitParameterValue(0)
        #if os(macOS)
        AudioUnitGetParameter(mixer, kStereoMixerParam_Volume, kAudioUnitScope_Input, 0, &value)
        #else
        AudioUnitGetParameter(mixer, kMultiChannelMixerParam_Volume, kAudioUnitScope_Input, 0, &value)
        var enabled = AudioUnitParameterValue(0)
        AudioUnitGetParameter(mixer, kMultiChannelMixerParam_Enable, kAudioUnitScope_Input, 0, &enabled)
        if enabled == 0 {
            value = 0
        }
        #endif
        return value
    }

    /// Caller holds `lifecycleLock`.
    private func applyGainLocked(_ state: GainState) {
        guard let mixer = audioUnitForMixer else { return }
        Self.applyGain(state, to: mixer)
    }

    private static func applyGain(_ state: GainState, to mixer: AudioUnit) {
        #if os(macOS)
        // The stereo mixer has no separate mute parameter: muting means gain 0.
        AudioUnitSetParameter(mixer, kStereoMixerParam_Volume, kAudioUnitScope_Input, 0, state.isMuted ? 0 : state.volume, 0)
        #else
        // The multi-channel mixer mutes through `Enable`, so the volume slider
        // keeps its own value independently.
        AudioUnitSetParameter(mixer, kMultiChannelMixerParam_Volume, kAudioUnitScope_Input, 0, state.volume, 0)
        AudioUnitSetParameter(mixer, kMultiChannelMixerParam_Enable, kAudioUnitScope_Input, 0, state.isMuted ? 0 : 1, 0)
        #endif
    }

    public init() {
        var newGraph: AUGraph?
        let graphStatus = NewAUGraph(&newGraph)
        guard graphStatus == noErr, let newGraph else {
            KSLog("[audio] AUGraph creation failed: \(graphStatus); audio output disabled")
            return
        }
        graph = newGraph
        var descriptionForTimePitch = AudioComponentDescription()
        descriptionForTimePitch.componentType = kAudioUnitType_FormatConverter
        descriptionForTimePitch.componentSubType = kAudioUnitSubType_NewTimePitch
        descriptionForTimePitch.componentManufacturer = kAudioUnitManufacturer_Apple
        var descriptionForDynamicsProcessor = AudioComponentDescription()
        descriptionForDynamicsProcessor.componentType = kAudioUnitType_Effect
        descriptionForDynamicsProcessor.componentManufacturer = kAudioUnitManufacturer_Apple
        descriptionForDynamicsProcessor.componentSubType = kAudioUnitSubType_DynamicsProcessor
        var descriptionForMixer = AudioComponentDescription()
        descriptionForMixer.componentType = kAudioUnitType_Mixer
        descriptionForMixer.componentManufacturer = kAudioUnitManufacturer_Apple
        #if os(macOS)
        descriptionForMixer.componentSubType = kAudioUnitSubType_StereoMixer
        #else
        descriptionForMixer.componentSubType = kAudioUnitSubType_MultiChannelMixer
        #endif
        var descriptionForOutput = AudioComponentDescription()
        descriptionForOutput.componentType = kAudioUnitType_Output
        descriptionForOutput.componentManufacturer = kAudioUnitManufacturer_Apple
        #if os(macOS)
        descriptionForOutput.componentSubType = kAudioUnitSubType_DefaultOutput
        #else
        descriptionForOutput.componentSubType = kAudioUnitSubType_RemoteIO
        #endif
        var nodeForTimePitch = AUNode()
        var nodeForDynamicsProcessor = AUNode()
        var nodeForMixer = AUNode()
        var nodeForOutput = AUNode()
        guard Self.checkStatus(AUGraphAddNode(newGraph, &descriptionForTimePitch, &nodeForTimePitch), "AUGraphAddNode(timePitch)"),
              Self.checkStatus(AUGraphAddNode(newGraph, &descriptionForMixer, &nodeForMixer), "AUGraphAddNode(mixer)"),
              Self.checkStatus(AUGraphAddNode(newGraph, &descriptionForDynamicsProcessor, &nodeForDynamicsProcessor), "AUGraphAddNode(dynamicsProcessor)"),
              Self.checkStatus(AUGraphAddNode(newGraph, &descriptionForOutput, &nodeForOutput), "AUGraphAddNode(output)"),
              Self.checkStatus(AUGraphOpen(newGraph), "AUGraphOpen")
        else { return }
        // Record what actually got attached: a later format change may have to
        // roll back out of this graph, and it must know which edges exist.
        var connections = GraphConnections()
        connections.timePitchToDynamics = Self.checkStatus(AUGraphConnectNodeInput(newGraph, nodeForTimePitch, 0, nodeForDynamicsProcessor, 0), "AUGraphConnectNodeInput(timePitch)")
        connections.dynamicsToMixer = Self.checkStatus(AUGraphConnectNodeInput(newGraph, nodeForDynamicsProcessor, 0, nodeForMixer, 0), "AUGraphConnectNodeInput(dynamicsProcessor)")
        connections.mixerToOutput = Self.checkStatus(AUGraphConnectNodeInput(newGraph, nodeForMixer, 0, nodeForOutput, 0), "AUGraphConnectNodeInput(mixer)")
        self.connections = connections
        guard connections.allConnected else { return }
        self.nodeForTimePitch = nodeForTimePitch
        self.nodeForDynamicsProcessor = nodeForDynamicsProcessor
        self.nodeForMixer = nodeForMixer
        self.nodeForOutput = nodeForOutput
        var timePitchUnit: AudioUnit?
        var dynamicsProcessorUnit: AudioUnit?
        var mixerUnit: AudioUnit?
        var outputUnit: AudioUnit?
        if Self.checkStatus(AUGraphNodeInfo(newGraph, nodeForTimePitch, &descriptionForTimePitch, &timePitchUnit), "AUGraphNodeInfo(timePitch)") {
            audioUnitForTimePitch = timePitchUnit
        }
        if Self.checkStatus(AUGraphNodeInfo(newGraph, nodeForDynamicsProcessor, &descriptionForDynamicsProcessor, &dynamicsProcessorUnit), "AUGraphNodeInfo(dynamicsProcessor)") {
            self.dynamicsProcessorUnit = dynamicsProcessorUnit
        }
        if Self.checkStatus(AUGraphNodeInfo(newGraph, nodeForMixer, &descriptionForMixer, &mixerUnit), "AUGraphNodeInfo(mixer)") {
            audioUnitForMixer = mixerUnit
        }
        if Self.checkStatus(AUGraphNodeInfo(newGraph, nodeForOutput, &descriptionForOutput, &outputUnit), "AUGraphNodeInfo(output)") {
            audioUnitForOutput = outputUnit
        }
        if let outputUnit {
            addRenderNotify(audioUnit: outputUnit)
        }
        var value = UInt32(1)
        if let timePitchUnit {
            AudioUnitSetProperty(timePitchUnit,
                                 kAudioOutputUnitProperty_EnableIO,
                                 kAudioUnitScope_Output, 0,
                                 &value,
                                 UInt32(MemoryLayout<UInt32>.size))
        }
        #if !os(macOS)
        outputLatency = AVAudioSession.sharedInstance().outputLatency
        #endif
    }

    public func prepare(audioFormat: AVAudioFormat) {
        prepare(audioFormat: audioFormat, generation: nil)
    }

    private func prepare(audioFormat: AVAudioFormat, generation: UInt64?) {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        let needsFormat = renderState.withLock { state in
            if let generation, state.generation != generation { return false }
            // Whether this call succeeds or not, the callback may dispatch the
            // next attempt now that this one has been handled.
            state.pendingFormatChange = false
            return state.format != audioFormat
        }
        guard needsFormat else { return }
        let previousFormat = renderState.withLock { $0.format }
        // A format change is only safe on a stopped, uninitialized graph:
        // `AudioUnitSetProperty(kAudioUnitProperty_StreamFormat)` fails with
        // `kAudioUnitErr_Initialized` otherwise, and the callback would then
        // render with a format Core Audio never accepted.
        guard let resume = stopGraphIfRunningLocked() else { return }
        guard uninitializeGraphLocked() else {
            if resume { playLocked() }
            return
        }
        // Snapshot the mixer's negotiated output bus before the new format is
        // written: the stereo mixer keeps its last output format when it
        // rejects a write, so rolling back to a mono format would otherwise
        // retain the rejected format's rate. If the snapshot cannot be read on
        // an already-prepared graph with a mixer, refuse to touch the units and
        // resume the prior configuration instead.
        let previousMixerOutput = mixerOutputFormatLocked()
        if previousFormat != nil, audioUnitForMixer != nil, previousMixerOutput == nil {
            KSLog("[audio] mixer output format snapshot unavailable; keeping previous configuration")
            if initializeGraphLocked() {
                applyStoredGainLocked()
                if resume { playLocked() }
            } else {
                resetRender(publishingFormat: nil)
            }
            return
        }
        // Until Core Audio accepts the new format, publish nothing: the render
        // callback matches frames against `nil` and zero-fills, which is the
        // safe state compared with a format the graph does not actually use.
        // Preserve a pending frame that already matches `audioFormat` so the
        // triggering frame of a format change is rendered instead of dropped.
        resetRender(publishingFormat: nil, preservingFrameWithFormat: audioFormat)
        #if !os(macOS)
        try? AVAudioSession.sharedInstance().setPreferredOutputNumberOfChannels(Int(audioFormat.channelCount))
        KSLog("[audio] set preferredOutputNumberOfChannels: \(audioFormat.channelCount)")
        #endif
        if configureFormatLocked(audioFormat), initializeGraphLocked() {
            publishFormatLocked(audioFormat)
            applyStoredGainLocked()
            if resume { playLocked() }
            return
        }
        // The new format was rejected. Drop any preserved frame for that
        // rejected format, then restore the last known-good format so the
        // published callback format never disagrees with Core Audio. The mixer
        // output bus is restored from the snapshot because the failed attempt
        // may have left a new output format behind.
        resetRender(publishingFormat: nil)
        if let previousFormat,
           configureFormatLocked(previousFormat, restoringMixerOutput: previousMixerOutput),
           initializeGraphLocked()
        {
            publishFormatLocked(previousFormat)
            applyStoredGainLocked()
            if resume { playLocked() }
        } else {
            KSLog("[audio] audio format change failed; output stays silent")
        }
    }

    /// Caller holds `lifecycleLock`.
    private func publishFormatLocked(_ format: AVAudioFormat) {
        renderState.withLock { state in
            state.format = format
            state.sampleSize = format.sampleSize
        }
    }

    /// Caller holds `lifecycleLock`. Invalidates any render snapshot taken by
    /// an in-flight callback and clears the frame cursor unless a pending frame
    /// already matches `preservedFormat`. When `format` is nil the callback
    /// also stops matching frames until a new format is accepted.
    private func resetRender(publishingFormat format: AVAudioFormat?,
                             preservingFrameWithFormat preservedFormat: AVAudioFormat? = nil)
    {
        let droppedFrame = renderState.withLock { state -> AudioFrame? in
            let dropped: AudioFrame?
            if let preservedFormat, state.frame?.audioFormat == preservedFormat {
                dropped = nil
            } else {
                dropped = state.frame
                state.frame = nil
                state.readOffset = 0
            }
            state.pendingClock = nil
            state.generation &+= 1
            state.pendingFormatChange = false
            if let format {
                state.format = format
                state.sampleSize = format.sampleSize
            } else {
                state.format = nil
                state.sampleSize = 0
            }
            return dropped
        }
        withExtendedLifetime(droppedFrame) {}
    }

    /// Caller holds `lifecycleLock`. Drops the buffered frame and its pending
    /// clock but keeps the callback format, so a flush does not silence a
    /// graph that is still configured.
    private func resetRenderBuffer() {
        renderState.withLock { state in
            state.frame = nil
            state.readOffset = 0
            state.pendingClock = nil
            state.generation &+= 1
            state.pendingFormatChange = false
        }
    }

    /// Caller holds `lifecycleLock`, and the graph is stopped and uninitialized.
    /// Detaches the inter-node connections that are still attached, applies the
    /// stream formats, and reconnects every missing edge. The graph owns the
    /// format of a connected input bus and keeps rejecting stream-format
    /// changes on it after the first `AUGraphInitialize`
    /// (`kAudioUnitErr_PropertyNotWritable`), even once the graph is
    /// uninitialized again; detaching makes those buses writable. Edges are
    /// tracked individually so a rollback out of a partially connected graph
    /// only touches edges that still exist. Returns false when the graph could
    /// not be reconfigured safely.
    private func configureFormatLocked(_ format: AVAudioFormat,
                                       restoringMixerOutput: AudioStreamBasicDescription? = nil) -> Bool
    {
        guard disconnectNodesLocked() else {
            // Put back whatever was detached before giving up.
            _ = reconnectNodesLocked()
            return false
        }
        let applied = applyFormatLocked(format, restoringMixerOutput: restoringMixerOutput)
        let reconnected = reconnectNodesLocked()
        return applied && reconnected
    }

    /// Caller holds `lifecycleLock`. Detaches only the edges that are currently
    /// attached: `AUGraphDisconnectNodeInput` fails on an edge that is already
    /// gone, which used to abandon the rollback and leave the rejected format
    /// in the graph. Returns false when an attached edge could not be detached.
    private func disconnectNodesLocked() -> Bool {
        guard let graph else { return false }
        var statuses = [OSStatus]()
        if connections.timePitchToDynamics {
            let status = AUGraphDisconnectNodeInput(graph, nodeForDynamicsProcessor, 0)
            statuses.append(status)
            if status == noErr {
                connections.timePitchToDynamics = false
            } else {
                KSLog("[audio] AUGraphDisconnectNodeInput(timePitch) failed: \(status)")
            }
        }
        if connections.dynamicsToMixer {
            let status = AUGraphDisconnectNodeInput(graph, nodeForMixer, 0)
            statuses.append(status)
            if status == noErr {
                connections.dynamicsToMixer = false
            } else {
                KSLog("[audio] AUGraphDisconnectNodeInput(dynamicsProcessor) failed: \(status)")
            }
        }
        if connections.mixerToOutput {
            let status = AUGraphDisconnectNodeInput(graph, nodeForOutput, 0)
            statuses.append(status)
            if status == noErr {
                connections.mixerToOutput = false
            } else {
                KSLog("[audio] AUGraphDisconnectNodeInput(mixer) failed: \(status)")
            }
        }
        return statuses.allSatisfy { $0 == noErr }
    }

    /// Caller holds `lifecycleLock`. Connects the edges that are missing and
    /// records each success, so a later rollback knows exactly what is
    /// attached. The test hook can reject a connection to exercise the
    /// partially connected rollback path.
    private func reconnectNodesLocked() -> Bool {
        guard let graph else { return false }
        var attempt = 0
        // Called before each actual connection attempt; the hook is only
        // installed by the safety tests, so it stays nil in normal operation.
        func connectionRejectedForTesting() -> Bool {
            let index = attempt
            attempt += 1
            guard let hook = connectFailureHookForTesting else { return false }
            return !hook(index)
        }
        if !connections.timePitchToDynamics {
            if connectionRejectedForTesting() {
                KSLog("[audio] AUGraphConnectNodeInput(timePitch) failure injected for testing")
            } else if Self.checkStatus(AUGraphConnectNodeInput(graph, nodeForTimePitch, 0, nodeForDynamicsProcessor, 0), "AUGraphConnectNodeInput(timePitch)") {
                connections.timePitchToDynamics = true
            }
        }
        if !connections.dynamicsToMixer {
            if connectionRejectedForTesting() {
                KSLog("[audio] AUGraphConnectNodeInput(dynamicsProcessor) failure injected for testing")
            } else if Self.checkStatus(AUGraphConnectNodeInput(graph, nodeForDynamicsProcessor, 0, nodeForMixer, 0), "AUGraphConnectNodeInput(dynamicsProcessor)") {
                connections.dynamicsToMixer = true
            }
        }
        if !connections.mixerToOutput {
            if connectionRejectedForTesting() {
                KSLog("[audio] AUGraphConnectNodeInput(mixer) failure injected for testing")
            } else if Self.checkStatus(AUGraphConnectNodeInput(graph, nodeForMixer, 0, nodeForOutput, 0), "AUGraphConnectNodeInput(mixer)") {
                connections.mixerToOutput = true
            }
        }
        return connections.allConnected
    }

    /// Caller holds `lifecycleLock`. The mixer's currently negotiated output
    /// bus format, captured before a format change so a rollback can restore
    /// it exactly. The stereo mixer keeps its last output format when it
    /// rejects a write, so without this snapshot a rejected format's rate
    /// would survive the rollback.
    private func mixerOutputFormatLocked() -> AudioStreamBasicDescription? {
        guard let mixer = audioUnitForMixer else { return nil }
        if failNextMixerSnapshotForTesting {
            failNextMixerSnapshotForTesting = false
            KSLog("[audio] mixer output snapshot failure injected for testing")
            return nil
        }
        var description = AudioStreamBasicDescription()
        var size = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
        guard AudioUnitGetProperty(mixer,
                                   kAudioUnitProperty_StreamFormat,
                                   kAudioUnitScope_Output, 0,
                                   &description,
                                   &size) == noErr,
              description.mSampleRate > 0
        else { return nil }
        return description
    }

    /// Caller holds `lifecycleLock`, and the graph is stopped and uninitialized.
    /// Returns false when Core Audio rejects a stream-format update, so the
    /// caller can restore the previous configuration instead of publishing a
    /// format the graph does not actually use. `restoringMixerOutput` makes the
    /// mixer's output bus take an exact previously negotiated format (rollback
    /// path) instead of keeping whatever the rejected attempt left there.
    private func applyFormatLocked(_ format: AVAudioFormat,
                                   restoringMixerOutput: AudioStreamBasicDescription? = nil) -> Bool
    {
        guard let description = format.formatDescription.audioStreamBasicDescription else {
            KSLog("[audio] audio format has no AudioStreamBasicDescription")
            return false
        }
        var audioStreamBasicDescription = description
        let audioStreamBasicDescriptionSize = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
        let channelLayout = format.channelLayout
        for unit in [audioUnitForTimePitch, dynamicsProcessorUnit, audioUnitForMixer, audioUnitForOutput].compactMap({ $0 }) {
            guard Self.checkStatus(AudioUnitSetProperty(unit,
                                                        kAudioUnitProperty_StreamFormat,
                                                        kAudioUnitScope_Input, 0,
                                                        &audioStreamBasicDescription,
                                                        audioStreamBasicDescriptionSize),
                                  "AudioUnitSetProperty(StreamFormat/input)")
            else { return false }
            if let channelLayout {
                // A layout a unit does not support must not disable audio; the
                // stream format is what the render callback relies on.
                AudioUnitSetProperty(unit,
                                     kAudioUnitProperty_AudioChannelLayout,
                                     kAudioUnitScope_Input, 0,
                                     channelLayout.layout,
                                     UInt32(MemoryLayout<AudioChannelLayout>.size))
            }
            if unit != audioUnitForOutput {
                if unit == audioUnitForMixer, let restoringMixerOutput {
                    // Rollback: put the exact negotiated output format back.
                    // The rejected attempt may have written a new one, and the
                    // keep-the-negotiated-layout fallback below would keep it.
                    var restored = restoringMixerOutput
                    let status = AudioUnitSetProperty(unit,
                                                      kAudioUnitProperty_StreamFormat,
                                                      kAudioUnitScope_Output, 0,
                                                      &restored,
                                                      audioStreamBasicDescriptionSize)
                    guard Self.checkStatus(status, "AudioUnitSetProperty(StreamFormat/mixer-restore)") else { return false }
                } else {
                    let outputStatus = AudioUnitSetProperty(unit,
                                                            kAudioUnitProperty_StreamFormat,
                                                            kAudioUnitScope_Output, 0,
                                                            &audioStreamBasicDescription,
                                                            audioStreamBasicDescriptionSize)
                    // The stereo mixer can only emit the hardware channel layout
                    // (it rejects a mono output bus), so a format it will not take
                    // is expected there: keep its negotiated output format. Every
                    // other output-scope rejection means the chain would disagree
                    // about the format, so abort and restore instead.
                    let mixerOutputKeepsItsLayout = unit == audioUnitForMixer && outputStatus == kAudioUnitErr_FormatNotSupported
                    if outputStatus != noErr, !mixerOutputKeepsItsLayout {
                        KSLog("[audio] AudioUnitSetProperty(StreamFormat/output) failed: \(outputStatus)")
                        return false
                    }
                }
                if let channelLayout {
                    AudioUnitSetProperty(unit,
                                         kAudioUnitProperty_AudioChannelLayout,
                                         kAudioUnitScope_Output, 0,
                                         channelLayout.layout,
                                         UInt32(MemoryLayout<AudioChannelLayout>.size))
                }
            }
            if unit == audioUnitForTimePitch {
                var inputCallbackStruct = renderCallbackStruct()
                guard Self.checkStatus(AudioUnitSetProperty(unit,
                                                            kAudioUnitProperty_SetRenderCallback,
                                                            kAudioUnitScope_Input, 0,
                                                            &inputCallbackStruct,
                                                            UInt32(MemoryLayout<AURenderCallbackStruct>.size)),
                                      "AudioUnitSetProperty(SetRenderCallback)")
                else { return false }
            }
        }
        withExtendedLifetime(channelLayout) {}
        return true
    }

    /// Caller holds `lifecycleLock`.
    private func initializeGraphLocked() -> Bool {
        guard let graph else { return false }
        if failNextInitializeForTesting {
            failNextInitializeForTesting = false
            KSLog("[audio] AUGraphInitialize failure injected for testing")
            return false
        }
        return Self.checkStatus(AUGraphInitialize(graph), "AUGraphInitialize")
    }

    /// Caller holds `lifecycleLock`.
    private func uninitializeGraphLocked() -> Bool {
        guard let graph else { return false }
        var initialized = DarwinBoolean(false)
        guard AUGraphIsInitialized(graph, &initialized) == noErr else { return false }
        guard initialized.boolValue else { return true }
        return Self.checkStatus(AUGraphUninitialize(graph), "AUGraphUninitialize")
    }

    /// Caller holds `lifecycleLock`. Returns whether the graph was running and
    /// is now stopped; `nil` means its state could not be determined or it
    /// could not be stopped, so it must not be reconfigured.
    private func stopGraphIfRunningLocked() -> Bool? {
        guard let graph else { return false }
        var running = DarwinBoolean(false)
        guard AUGraphIsRunning(graph, &running) == noErr else { return nil }
        guard running.boolValue else { return false }
        guard AUGraphStop(graph) == noErr else { return nil }
        return true
    }

    /// Caller holds `lifecycleLock`.
    private func applyStoredGainLocked() {
        let state = gainState.withLock { $0 }
        applyGainLocked(state)
    }

    @discardableResult
    private static func checkStatus(_ status: OSStatus, _ operation: String) -> Bool {
        if status != noErr {
            KSLog("[audio] \(operation) failed: \(status)")
        }
        return status == noErr
    }

    public func flush() {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        guard let resume = stopGraphIfRunningLocked() else { return }
        resetRenderBuffer()
        #if !os(macOS)
        outputLatency = AVAudioSession.sharedInstance().outputLatency
        #endif
        if resume { playLocked() }
    }

    deinit {
        // Remove the post-render notify before the graph dies: it dereferences
        // `self` unretained from the realtime thread, so a render tick that
        // arrives after deallocation calls into freed memory.
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        teardownLocked()
    }

    /// Caller holds `lifecycleLock`.
    private func teardownLocked() {
        guard let graph else { return }
        AUGraphStop(graph)
        if let audioUnitForOutput {
            AudioUnitRemoveRenderNotify(audioUnitForOutput, AudioGraphPlayer.renderNotifyProc, Unmanaged.passUnretained(self).toOpaque())
        }
        AUGraphUninitialize(graph)
        AUGraphClose(graph)
        DisposeAUGraph(graph)
        resetRender(publishingFormat: nil)
        self.graph = nil
        audioUnitForTimePitch = nil
        audioUnitForMixer = nil
        audioUnitForOutput = nil
        dynamicsProcessorUnit = nil
    }
}

// MARK: - Internal test hooks

extension AudioGraphPlayer {
    /// The units Core Audio actually resolved, so the safety tests can query
    /// the stream format the graph really holds.
    var timePitchUnitForTesting: AudioUnit? {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        return audioUnitForTimePitch
    }

    var mixerUnitForTesting: AudioUnit? {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        return audioUnitForMixer
    }

    /// The format the render callback matches frames against. It is published
    /// only after Core Audio accepted it.
    var callbackAudioFormatForTesting: AVAudioFormat? {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        return renderState.withLock { $0.format }
    }

    /// Simulates `AUGraphNodeInfo` failing to resolve the mixer node, so the
    /// safety tests can prove gain handling never traps without one.
    func simulateUnavailableMixerForTesting() {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        audioUnitForMixer = nil
    }

    /// Whether Core Audio reports the graph as initialized.
    var isGraphInitializedForTesting: Bool {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        guard let graph else { return false }
        var initialized = DarwinBoolean(false)
        return AUGraphIsInitialized(graph, &initialized) == noErr && initialized.boolValue
    }

    /// Holds `lifecycleLock` while running `body`, so the safety tests can
    /// prove the render-thread-facing getters never wait for it. `body` must
    /// not call back into the player.
    func withLifecycleLockForTesting(_ body: () -> Void) {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        body()
    }

    /// Installs a hook consulted before each inter-node reconnect attempt;
    /// returning false simulates `AUGraphConnectNodeInput` failing, which lets
    /// the tests drive rollback out of a partially connected graph. Pass nil
    /// to restore normal connections.
    func setConnectFailureHookForTesting(_ hook: ((Int) -> Bool)?) {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        connectFailureHookForTesting = hook
    }

    /// Fails the next `AUGraphInitialize` once, so the tests can drive the
    /// rollback path that restores the previous configuration.
    func failNextGraphInitializeForTesting() {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        failNextInitializeForTesting = true
    }

    /// Fails the next mixer output ASBD snapshot once, so the tests can verify
    /// that re-prepare refuses to mutate a working graph without a rollback snapshot.
    func failNextMixerOutputSnapshotForTesting() {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        failNextMixerSnapshotForTesting = true
    }

    /// Installs a hook around the Core Audio rate readback inside `playbackRate.set`
    /// so tests can pause before `AudioUnitGetParameter` runs and simulate readback failure.
    func setPlaybackRateReadbackHookForTesting(_ hook: ((() -> Float?) -> Float?)?) {
        lifecycleLock.lock()
        defer { lifecycleLock.unlock() }
        playbackRateReadbackHookForTesting = hook
    }
}

extension AudioGraphPlayer {
    private static let renderNotifyProc: AURenderCallback = { refCon, ioActionFlags, inTimeStamp, _, _, _ in
        let `self` = Unmanaged<AudioGraphPlayer>.fromOpaque(refCon).takeUnretainedValue()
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
            let `self` = Unmanaged<AudioGraphPlayer>.fromOpaque(refCon).takeUnretainedValue()
            self.audioPlayerShouldInputData(ioData: UnsafeMutableAudioBufferListPointer(ioData), numberOfFrames: inNumberFrames)
            return noErr
        }
        return inputCallbackStruct
    }

    private func addRenderNotify(audioUnit: AudioUnit) {
        Self.checkStatus(AudioUnitAddRenderNotify(audioUnit, AudioGraphPlayer.renderNotifyProc, Unmanaged.passUnretained(self).toOpaque()),
                         "AudioUnitAddRenderNotify")
    }

    func audioPlayerShouldInputData(ioData: UnsafeMutableAudioBufferListPointer, numberOfFrames: UInt32) {
        // Pulling a frame can enter the decoder, so do it on a snapshot and
        // publish the cursor only if prepare/flush hasn't replaced the state.
        // Everything the control thread writes (source, frame, format) is
        // reached through `renderState`, never as an unsynchronized property.
        var render = renderState.withLock { $0 }
        var ioDataWriteOffset = 0
        var numberOfSamples = numberOfFrames
        let sampleByteSize = Int(render.sampleSize)
        var pendingClock: (frame: AudioFrame, offset: UInt32)?
        var newFormat: AVAudioFormat?
        while numberOfSamples > 0 {
            if render.frame == nil {
                render.frame = render.source?.getAudioOutputRender()
                render.readOffset = 0
            }
            guard let frame = render.frame else {
                break
            }
            let readOffset = render.readOffset
            guard readOffset < frame.numberOfSamples else {
                render.frame = nil
                continue
            }
            if render.format != frame.audioFormat {
                // Reconfigure on the main thread once per outstanding request;
                // every callback used to enqueue another prepare while the
                // main queue was busy.
                newFormat = frame.audioFormat
                break
            }
            let framesToCopy = min(numberOfSamples, frame.numberOfSamples - readOffset)
            let bytesToCopy = Int(framesToCopy) * sampleByteSize
            let offset = Int(readOffset) * sampleByteSize
            let sourceSize = frame.dataSize
            let readable = offset < sourceSize ? sourceSize - offset : 0
            // Realtime thread: touch every destination buffer, never write past
            // it, and zero-fill what the frame does not supply (unmapped
            // channels, missing planes, truncated samples) so stale buffer
            // memory is never played.
            for i in ioData.indices {
                let capacity = Int(ioData[i].mDataByteSize)
                guard ioDataWriteOffset < capacity, let destination = ioData[i].mData else { continue }
                let output = destination + ioDataWriteOffset
                let writable = min(bytesToCopy, capacity - ioDataWriteOffset)
                var copied = 0
                if sampleByteSize > 0, readable > 0, i < frame.data.count, let source = frame.data[i] {
                    // Copy whole samples; a truncated sample is silence.
                    let available = min(writable, readable)
                    copied = available - available % sampleByteSize
                    if copied > 0 {
                        output.copyMemory(from: source + offset, byteCount: copied)
                    }
                }
                if copied < writable {
                    memset(output + copied, 0, writable - copied)
                }
            }
            numberOfSamples -= framesToCopy
            ioDataWriteOffset += bytesToCopy
            render.readOffset = readOffset + framesToCopy
            // Keep the last copied sample reachable for the post-render clock
            // even when the callback ends exactly on a frame boundary.
            pendingClock = (frame, render.readOffset)
        }
        for i in ioData.indices {
            let capacity = Int(ioData[i].mDataByteSize)
            guard ioDataWriteOffset < capacity, let destination = ioData[i].mData else { continue }
            memset(destination + ioDataWriteOffset, 0, capacity - ioDataWriteOffset)
        }

        let generation = render.generation
        let frame = render.frame
        let readOffset = render.readOffset
        let hasNewFormat = newFormat != nil
        let shouldPrepare = renderState.withLock { state in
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

    private func audioPlayerDidRenderSample(sampleTimestamp _: AudioTimeStamp) {
        let (clock, latency, source) = renderState.withLock { state in
            defer { state.pendingClock = nil }
            return (state.pendingClock, state.outputLatency, state.source)
        }
        if let (frame, offset) = clock, let position = frame.timestamp(afterReading: offset) {
            var time = frame.presentationTime(for: position)
            // A negative or zero PTS can be a valid stream start; only the
            // invalid/indefinite conversion means there is no clock yet.
            guard time.isNumeric else { return }
            if latency != 0 {
                time = time - CMTime(seconds: latency, preferredTimescale: time.timescale)
            }
            source?.setAudio(time: time, position: frame.position)
        }
    }
}
