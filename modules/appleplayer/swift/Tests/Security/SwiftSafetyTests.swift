import AppKit
import AudioToolbox
import AVFoundation
import Libavcodec
import Libavfilter
import Libavutil
import Metal
import os
import Testing
@testable import KSPlayer

@Suite(.mediaFixture)
struct SwiftSafetyTests {
    @MainActor
    @Test(.enabled(if: MetalRender.device != nil))
    func packedMetalPipelinesMatchTheirRenderTargets() throws {
        let device = try #require(MetalRender.device)
        let queue = try #require(device.makeCommandQueue())
        let sourceDescriptor = MTLTextureDescriptor.texture2DDescriptor(pixelFormat: .bgra8Unorm, width: 8, height: 8, mipmapped: false)
        sourceDescriptor.usage = [.renderTarget, .shaderRead]
        let source = try #require(device.makeTexture(descriptor: sourceDescriptor))
        let command = try #require(queue.makeCommandBuffer())
        let clearPass = MTLRenderPassDescriptor()
        clearPass.colorAttachments[0].texture = source
        clearPass.colorAttachments[0].loadAction = .clear
        clearPass.colorAttachments[0].storeAction = .store
        clearPass.colorAttachments[0].clearColor = MTLClearColorMake(1, 1, 1, 1)
        let clear = try #require(command.makeRenderCommandEncoder(descriptor: clearPass))
        clear.endEncoding()

        let formats: [(Int32, MTLPixelFormat)] = [(8, .bgra8Unorm), (10, .bgr10a2Unorm), (16, .rgba16Float)]
        for display in [DisplayEnum.plane, .vr] {
            var pipelines = Set<ObjectIdentifier>()
            for (depth, format) in formats {
                #expect(KSOptions.colorPixelFormat(bitDepth: depth) == format)
                let pipeline = try #require(display.pipeline(planeCount: 1, bitDepth: depth))
                #expect(pipelines.insert(ObjectIdentifier(pipeline)).inserted)

                let descriptor = MTLTextureDescriptor.texture2DDescriptor(pixelFormat: format, width: 8, height: 8, mipmapped: false)
                descriptor.usage = .renderTarget
                let target = try #require(device.makeTexture(descriptor: descriptor))
                let pass = MTLRenderPassDescriptor()
                pass.colorAttachments[0].texture = target
                pass.colorAttachments[0].loadAction = .clear
                pass.colorAttachments[0].storeAction = .store
                let encoder = try #require(command.makeRenderCommandEncoder(descriptor: pass))
                encoder.setRenderPipelineState(pipeline)
                encoder.setFragmentTexture(source, index: 0)
                display.set(encoder: encoder)
                encoder.endEncoding()
            }
        }
        command.commit()
        command.waitUntilCompleted()
        #expect(command.status == .completed)
    }

    @Test func ffmpegBufferArgumentsHandleUnknownSampleFormats() {
        var params = AVBufferSrcParameters()
        params.sample_rate = 48_000
        params.time_base = AVRational(num: 1, den: 48_000)
        params.ch_layout = .defaultValue
        for format in [AV_SAMPLE_FMT_NONE.rawValue, Int32.max] {
            params.format = format
            #expect(params.arg.contains("sample_fmt=none:"))
        }
        params.format = AV_SAMPLE_FMT_FLTP.rawValue
        #expect(params.arg.contains("sample_fmt=fltp:"))
    }

    @MainActor
    @Test func audioGraphClearsUnwrittenSamplesWhenTheFormatChanges() throws {
        let expected = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let changed = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        #expect(expected.channelLayout == nil)
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: expected)
        let source = SwiftSafetyAudioSource([
            audioFrame(format: expected, sample: 0.25),
            audioFrame(format: changed, sample: 0.75),
        ])
        graph.renderSource = source

        #expect(renderSamples(graph.audioPlayerShouldInputData) == [0.25, 0, 0, 0])
        #expect(source.frames.isEmpty)
    }

    @MainActor
    @Test func audioGraphMuteAndVolumeStateMachine() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: format)
        #expect(graph.volume == 1.0)
        #expect(!graph.isMuted)
        #expect(graph.appliedMixerGain == 1.0)

        // Startup order: volume first, then unmute. Neither default may be
        // mistaken for "muted", which used to silence playback immediately.
        graph.volume = 1.0
        graph.isMuted = false
        #expect(graph.volume == 1.0)
        #expect(!graph.isMuted)
        #expect(graph.appliedMixerGain == 1.0)

        // Repeating a mute must not remember gain 0 as the volume to restore.
        graph.isMuted = true
        graph.isMuted = true
        graph.isMuted = false
        #expect(graph.volume == 1.0)
        #expect(!graph.isMuted)
        #expect(graph.appliedMixerGain == 1.0)

        // A volume change while muted is stored, not applied (which would
        // unmute the mixer), and unmuting restores it instead of clobbering it.
        graph.isMuted = true
        graph.volume = 0.6
        #expect(graph.isMuted)
        #expect(abs(graph.volume - 0.6) < 0.0001)
        #expect(graph.appliedMixerGain == 0)
        graph.isMuted = false
        #expect(!graph.isMuted)
        #expect(abs(graph.volume - 0.6) < 0.0001)
        #expect(abs(graph.appliedMixerGain - 0.6) < 0.0001)

        // Volume 0 is a legitimate volume, not a mute.
        graph.volume = 0
        #expect(!graph.isMuted)
        #expect(graph.appliedMixerGain == 0)
        graph.volume = 1
        #expect(graph.appliedMixerGain == 1.0)

        // Non-finite input is ignored and the lower bound clamps at silence,
        // but a finite boost above 1.0 is a working mixer gain, not an invalid
        // volume: it must be stored and applied so direct callers keep the
        // amplitude boost the previous setter allowed.
        graph.volume = .nan
        #expect(graph.volume == 1.0)
        graph.volume = .infinity
        #expect(graph.volume == 1.0)
        graph.volume = -.infinity
        #expect(graph.volume == 1.0)
        graph.volume = -1
        #expect(graph.volume == 0)
        #expect(graph.appliedMixerGain == 0)
        graph.volume = 2
        #expect(graph.volume == 2.0)
        #expect(graph.appliedMixerGain == 2.0)
        graph.isMuted = true
        #expect(graph.appliedMixerGain == 0)
        graph.isMuted = false
        #expect(graph.appliedMixerGain == 2.0)
    }

    @MainActor
    @Test func audioGraphReconfiguresCoreAudioWhenPreparedTwice() throws {
        let first = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        let second = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: first)
        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 44_100)

        // A second prepare must uninitialize the graph before touching the
        // stream formats, or Core Audio keeps the old format while the
        // callback is told to render the new one.
        graph.volume = 0.5
        graph.isMuted = true
        graph.prepare(audioFormat: second)
        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 48_000)

        let timePitch = try #require(graph.timePitchUnitForTesting)
        #expect(try streamSampleRate(of: timePitch, scope: kAudioUnitScope_Input) == 48_000)
        let mixer = try #require(graph.mixerUnitForTesting)
        #expect(try streamSampleRate(of: mixer, scope: kAudioUnitScope_Input) == 48_000)

        // Initializing the graph resets the mixer, so the stored gain and mute
        // state must be re-applied after the new format is in place.
        #expect(graph.volume == 0.5)
        #expect(graph.isMuted)
        #expect(graph.appliedMixerGain == 0)
        graph.isMuted = false
        #expect(!graph.isMuted)
        #expect(abs(graph.appliedMixerGain - 0.5) < 0.0001)
    }

    /// The render delegate reads player state from the realtime thread while
    /// `pause()` holds `lifecycleLock` inside `AUGraphStop` (which waits for
    /// that callback to return). A getter that took the lifecycle lock would
    /// deadlock the audio thread against the control thread.
    @MainActor
    @Test func audioGraphRenderFacingGettersNeverWaitForTheLifecycleLock() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: format)
        graph.playbackRate = 1.5
        graph.volume = 0.5
        graph.isMuted = true

        // Hold `lifecycleLock` on a background thread, as `pause()` does while
        // waiting for `AUGraphStop` to drain the render callback.
        let lockHeld = DispatchSemaphore(value: 0)
        let releaseLock = DispatchSemaphore(value: 0)
        Thread {
            graph.withLifecycleLockForTesting {
                lockHeld.signal()
                _ = releaseLock.wait(timeout: .now() + 10)
            }
        }.start()
        #expect(lockHeld.wait(timeout: .now() + 5) == .success)

        // Reading the render-facing getters must not wait for that lock.
        let readsFinished = DispatchSemaphore(value: 0)
        var rate: Float = 0
        var volume: Float = 0
        var muted = false
        Thread {
            rate = graph.playbackRate
            volume = graph.volume
            muted = graph.isMuted
            readsFinished.signal()
        }.start()
        let finished = readsFinished.wait(timeout: .now() + 5)
        releaseLock.signal()
        #expect(finished == .success)
        if finished == .success {
            #expect(abs(rate - 1.5) < 0.0001)
            #expect(abs(volume - 0.5) < 0.0001)
            #expect(muted)
        }
    }

    /// A single failed reconnect used to leave an edge detached, and the
    /// rollback then tried to disconnect that already-detached edge, got
    /// `kAUGraphErr_InvalidConnection` and abandoned the rollback instead of
    /// restoring the previous format.
    @MainActor
    @Test func audioGraphRollsBackThroughAPartiallyFailedReconnect() throws {
        let previous = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        let rejected = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: previous)
        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 44_100)

        // Reject exactly one inter-node reconnect during the next prepare, so
        // the failed format change leaves the graph partially connected.
        var failuresRemaining = 1
        graph.setConnectFailureHookForTesting { _ in
            guard failuresRemaining > 0 else { return true }
            failuresRemaining -= 1
            return false
        }
        defer { graph.setConnectFailureHookForTesting(nil) }

        graph.prepare(audioFormat: rejected)

        // The rollback must detach only the edges that are still attached and
        // restore the last known-good format, leaving a working graph.
        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 44_100)
        let timePitch = try #require(graph.timePitchUnitForTesting)
        #expect(try streamSampleRate(of: timePitch, scope: kAudioUnitScope_Input) == 44_100)
        let mixer = try #require(graph.mixerUnitForTesting)
        #expect(try streamSampleRate(of: mixer, scope: kAudioUnitScope_Input) == 44_100)
        #expect(graph.isGraphInitializedForTesting)

        // And the restored graph still plays and renders the restored format.
        graph.play()
        graph.pause()
        let source = SwiftSafetyAudioSource([audioFrame(format: previous, sample: 0.5)])
        graph.renderSource = source
        #expect(renderSamples(graph.audioPlayerShouldInputData) == [0.5, 0, 0, 0])
    }

    /// The stereo mixer keeps its last output format when it rejects a write,
    /// so rolling back from a rejected multichannel/high-rate format to mono
    /// used to republish the old format while the mixer output bus stayed at
    /// the rejected rate. Rollback must restore the negotiated output bus.
    @MainActor
    @Test func audioGraphRollbackRestoresTheMixerOutputBus() throws {
        let mono = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        let stereo = try #require(AVAudioFormat(standardFormatWithSampleRate: 96_000, channels: 2))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: mono)
        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 44_100)

        let mixer = try #require(graph.mixerUnitForTesting)
        #expect(try streamSampleRate(of: mixer, scope: kAudioUnitScope_Output) == 44_100)

        // The 96 kHz stereo write is accepted by the units, then graph
        // initialization fails; rollback must restore both NewTimePitch and
        // the mixer output bus instead of keeping the rejected 96 kHz rate.
        graph.failNextGraphInitializeForTesting()
        graph.prepare(audioFormat: stereo)

        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 44_100)
        let timePitch = try #require(graph.timePitchUnitForTesting)
        #expect(try streamSampleRate(of: timePitch, scope: kAudioUnitScope_Input) == 44_100)
        #expect(try streamSampleRate(of: mixer, scope: kAudioUnitScope_Output) == 44_100)
        #expect(graph.isGraphInitializedForTesting)
    }

    /// `playbackRate.set` must only publish the rate after Core Audio confirms
    /// the readback under `lifecycleLock`. While paused before readback, a
    /// concurrent getter on another thread must return immediately with the
    /// previous rate, update once readback succeeds, and retain the previous
    /// rate if readback fails.
    @MainActor
    @Test func audioGraphPlaybackRateGetterPublishesOnlyConfirmedUnitRate() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: format)
        #expect(abs(graph.playbackRate - 1.0) < 0.0001)

        let readbackEntered = DispatchSemaphore(value: 0)
        let releaseReadback = DispatchSemaphore(value: 0)
        let setterGroup = DispatchGroup()
        var released = false
        let releaseOnce = {
            guard !released else { return }
            released = true
            releaseReadback.signal()
        }

        graph.setPlaybackRateReadbackHookForTesting { performReadback in
            readbackEntered.signal()
            guard releaseReadback.wait(timeout: .now() + 10) == .success else {
                return nil
            }
            return performReadback()
        }
        defer {
            releaseOnce()
            if setterGroup.wait(timeout: .now() + 5) == .success {
                graph.setPlaybackRateReadbackHookForTesting(nil)
            } else {
                setterGroup.notify(queue: .global()) {
                    graph.setPlaybackRateReadbackHookForTesting(nil)
                }
            }
        }

        setterGroup.enter()
        Thread {
            defer { setterGroup.leave() }
            graph.playbackRate = 1.5
        }.start()
        try #require(readbackEntered.wait(timeout: .now() + 5) == .success)

        // Setter already holds `lifecycleLock` and wrote to Core Audio, but
        // `AudioUnitGetParameter` has not run yet. A concurrent getter on
        // another thread must complete BEFORE readback is released (proving it
        // never waits for `lifecycleLock`) and still report 1.0.
        let getterDone = DispatchSemaphore(value: 0)
        let observedLock = OSAllocatedUnfairLock<Float>(initialState: 0)
        Thread {
            let value = graph.playbackRate
            observedLock.withLock { $0 = value }
            getterDone.signal()
        }.start()
        try #require(getterDone.wait(timeout: .now() + 2) == .success)
        let observedDuringWrite = observedLock.withLock { $0 }
        #expect(abs(observedDuringWrite - 1.0) < 0.0001)

        releaseOnce()
        try #require(setterGroup.wait(timeout: .now() + 5) == .success)
        #expect(abs(graph.playbackRate - 1.5) < 0.0001)

        // If a later readback fails, the hook must actually execute and the
        // getter must retain the last confirmed rate (1.5).
        var failHookCount = 0
        graph.setPlaybackRateReadbackHookForTesting { _ in
            failHookCount += 1
            return nil
        }
        graph.playbackRate = 2.0
        #expect(failHookCount == 1)
        #expect(abs(graph.playbackRate - 1.5) < 0.0001)
    }

    /// Re-preparing a working graph with a mixer requires a valid mixer output
    /// snapshot so rollback can restore it. If reading that snapshot fails,
    /// `prepare` must keep the previous configuration untouched rather than
    /// writing a new format that cannot be rolled back cleanly.
    @MainActor
    @Test func audioGraphRefusesReconfigureWhenMixerSnapshotFails() throws {
        let mono = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        let stereo = try #require(AVAudioFormat(standardFormatWithSampleRate: 96_000, channels: 2))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: mono)
        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 44_100)

        let mixer = try #require(graph.mixerUnitForTesting)
        #expect(try streamSampleRate(of: mixer, scope: kAudioUnitScope_Output) == 44_100)

        graph.failNextMixerOutputSnapshotForTesting()
        graph.prepare(audioFormat: stereo)

        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 44_100)
        let timePitch = try #require(graph.timePitchUnitForTesting)
        #expect(try streamSampleRate(of: timePitch, scope: kAudioUnitScope_Input) == 44_100)
        #expect(try streamSampleRate(of: mixer, scope: kAudioUnitScope_Output) == 44_100)
        #expect(graph.isGraphInitializedForTesting)
    }

    @MainActor
    @Test func audioGraphSurvivesAMissingMixerUnit() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let changed = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: format)
        // Simulate `AUGraphNodeInfo` failing to resolve the mixer node.
        graph.simulateUnavailableMixerForTesting()

        // Gain requests, the readback and a re-prepare must all degrade to
        // no-ops without force-unwrapping the missing mixer.
        graph.volume = 0.5
        graph.isMuted = true
        #expect(graph.volume == 0.5)
        #expect(graph.isMuted)
        #expect(graph.appliedMixerGain == 0)
        graph.prepare(audioFormat: changed)
        #expect(graph.callbackAudioFormatForTesting?.sampleRate == 44_100)
        #expect(graph.volume == 0.5)
        #expect(graph.isMuted)
        graph.isMuted = false
        #expect(!graph.isMuted)
        #expect(graph.volume == 0.5)
    }

    private func streamSampleRate(of unit: AudioUnit, scope: AudioUnitScope) throws -> Double {
        var description = AudioStreamBasicDescription()
        var size = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
        let status = AudioUnitGetProperty(unit,
                                          kAudioUnitProperty_StreamFormat,
                                          scope, 0,
                                          &description,
                                          &size)
        try #require(status == noErr)
        return description.mSampleRate
    }

    @MainActor
    @Test func audioGraphZeroesUnmappedChannelsAndTruncatedTails() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let graph = AudioGraphPlayer()
        graph.prepare(audioFormat: format)

        // One mono plane carrying a single sample, but only five bytes are
        // readable: the half-copied second sample and the second output
        // channel must both be silence instead of stale buffer memory.
        let frame = AudioFrame(dataSize: 5, audioFormat: format)
        frame.numberOfSamples = 2
        frame.data[0]?.withMemoryRebound(to: Float.self, capacity: 1) { $0.pointee = 0.25 }
        let source = SwiftSafetyAudioSource([frame])
        graph.renderSource = source

        let stereo = renderStereo(graph.audioPlayerShouldInputData)
        #expect(stereo.left == [0.25, 0, 0, 0])
        #expect(stereo.right == [0, 0, 0, 0])

        // A frame without any readable payload still silences every channel.
        let emptyFrame = AudioFrame(dataSize: 0, audioFormat: format)
        emptyFrame.numberOfSamples = 1
        let emptySource = SwiftSafetyAudioSource([emptyFrame])
        graph.renderSource = emptySource
        let silent = renderStereo(graph.audioPlayerShouldInputData)
        #expect(silent.left == [0, 0, 0, 0])
        #expect(silent.right == [0, 0, 0, 0])

        // A nil output pointer must be skipped, not dereferenced; the other
        // channel still receives the sample.
        let truncatedFrame = AudioFrame(dataSize: 5, audioFormat: format)
        truncatedFrame.numberOfSamples = 2
        truncatedFrame.data[0]?.withMemoryRebound(to: Float.self, capacity: 1) { $0.pointee = 0.25 }
        let truncatedSource = SwiftSafetyAudioSource([truncatedFrame])
        graph.renderSource = truncatedSource
        let nilRight = renderStereo(graph.audioPlayerShouldInputData, nilRight: true)
        #expect(nilRight.left == [0.25, 0, 0, 0])
        #expect(nilRight.right == [-1, -1, -1, -1])
    }

    @MainActor
    @Test func audioUnitClearsUnwrittenSamplesWhenTheFormatChanges() async throws {
        let expected = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let changed = try #require(AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1))
        #expect(expected.channelLayout == nil)
        // GenericOutput supports manual rendering without a physical output route.
        let player = AudioUnitPlayer { description in
            description.componentSubType = kAudioUnitSubType_GenericOutput
            return AudioComponentFindNext(nil, &description)
        }
        player.prepare(audioFormat: expected)
        let source = SwiftSafetyAudioSource([
            audioFrame(format: expected, sample: 0.25),
            audioFrame(format: changed, sample: 0.75),
        ])
        player.renderSource = source

        #expect(renderSamples(player.audioPlayerShouldInputData) == [0.25, 0, 0, 0])
        #expect(source.frames.isEmpty)
        player.flush()
        // The format change queued by the previous callback must not undo the flush.
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        source.frames = [audioFrame(format: expected, sample: 0.5)]
        #expect(renderSamples(player.audioPlayerShouldInputData) == [0.5, 0, 0, 0])
        source.frames = [audioFrame(format: expected, sample: 0.5)]
        player.isMuted = true
        #expect(renderSamples(player.audioPlayerShouldInputData) == [0, 0, 0, 0])
        #expect(source.frames.isEmpty)
    }

    @MainActor
    @Test func audioUnitToleratesUnavailableOutput() throws {
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let player = AudioUnitPlayer(findOutputComponent: { _ in nil })
        player.prepare(audioFormat: format)
        player.play()
        player.flush()
        player.pause()
        #expect(renderSamples(player.audioPlayerShouldInputData) == [0, 0, 0, 0])
    }

    @Test func malformedM3ULinesTerminateAndPreserveFollowingEntries() {
        // Keep the test bounded even if a regression makes Scanner spin.
        // Use a dedicated thread so parallel Swift Testing jobs cannot starve the parser on DispatchQueue.global().
        let completed = DispatchSemaphore(value: 0)
        Thread {
            defer { completed.signal() }
            for input in ["#EXTINF:-1", "#EXTINF:-1 tvg-id=\"missing comma\"", "#EXTINF:-1 =broken"] {
                #expect(Scanner(string: input).parseM3U() == nil)
            }
            let entries = Data("""
            #EXTM3U
            #EXTINF:-1 tvg-name="Broken entry"
            https://example.com/broken
            #EXTINF:-1 tvg-name="Valid, name", Valid title
            https://example.com/valid
            #EXTINF:0,
            https://example.com/untitled
            """.utf8).parsePlaylist()
            #expect(entries.map(\.0) == ["Valid title", "untitled"])
            #expect(entries.first?.1.absoluteString == "https://example.com/valid")
            #expect(entries.first?.2["tvg-name"] == "Valid, name")
        }.start()
        #expect(completed.wait(timeout: .now() + 15) == .success)
    }

    @Test func subtitleDownloadsIsolateSanitizedNamesAndKeepTheURLOnFailure() throws {
        let files = FileManager.default
        let remote = try #require(URL(string: "https://example.com/subtitle"))
        let first = URLSubtitleInfo(subtitleID: "first", name: "original", url: remote)
        let second = URLSubtitleInfo(subtitleID: "second", name: "original", url: remote)
        let scratch = files.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try files.createDirectory(at: scratch, withIntermediateDirectories: false)
        defer { try? files.removeItem(at: scratch) }
        let temporaryURL = scratch.appendingPathComponent("download")
        let payload = Data("subtitle data".utf8)
        try payload.write(to: temporaryURL)

        for filename in ["", ".", "..", "/", "../..", "bad\0name.srt"] {
            first.storeDownload(filename: filename, temporaryURL: temporaryURL)
            #expect(first.downloadURL == remote)
            #expect(first.name == "original")
            #expect(files.fileExists(atPath: temporaryURL.path))
        }
        first.storeDownload(filename: "../../sample.srt", temporaryURL: temporaryURL)
        let saved = first.downloadURL
        let firstDirectory = saved.deletingLastPathComponent()
        try #require(saved.isFileURL)
        defer { try? files.removeItem(at: firstDirectory) }
        #expect(first.name == "sample.srt")
        #expect(saved.lastPathComponent == "sample.srt")
        #expect(firstDirectory.deletingLastPathComponent().resolvingSymlinksInPath() == files.temporaryDirectory.resolvingSymlinksInPath())
        #expect(try Data(contentsOf: saved) == payload)

        first.storeDownload(filename: "missing.srt", temporaryURL: temporaryURL)
        #expect(first.downloadURL == saved)
        #expect(first.name == "sample.srt")

        try payload.write(to: temporaryURL)
        second.storeDownload(filename: "..\\..\\sample.srt", temporaryURL: temporaryURL)
        try #require(second.downloadURL.isFileURL)
        let secondDirectory = second.downloadURL.deletingLastPathComponent()
        defer { try? files.removeItem(at: secondDirectory) }
        #expect(second.downloadURL.lastPathComponent == "sample.srt")
        #expect(secondDirectory != firstDirectory)
        #expect(try Data(contentsOf: second.downloadURL) == payload)
    }

    @Test func assStyleAndDialogueMarginsRejectNonFiniteValuesAndClampFiniteValues() throws {
        let base = TextPosition()
        for invalid in ["NaN", "Inf", "-Inf"] {
            let style = [
                "MarginL": invalid, "MarginR": invalid, "MarginV": invalid,
                "BorderStyle": "1", "Outline": invalid, "Shadow": invalid, "BackColour": "&H00000000",
            ].parseASSStyle()
            #expect(style.textPosition.leftMargin == base.leftMargin)
            #expect(style.textPosition.rightMargin == base.rightMargin)
            #expect(style.textPosition.verticalMargin == base.verticalMargin)
            #expect(style.attrs[.strokeWidth] == nil)
            #expect(style.attrs[.shadow] == nil)
        }
        let style = [
            "MarginL": "1e300", "MarginR": "-1e300", "MarginV": "9000",
            "BorderStyle": "1", "Outline": "1e300", "Shadow": "1e300", "BackColour": "&H00000000",
        ].parseASSStyle()
        #expect(style.textPosition.leftMargin == 4096)
        #expect(style.textPosition.rightMargin == 0)
        #expect(style.textPosition.verticalMargin == 4096)
        #expect((style.attrs[.strokeWidth] as? NSNumber)?.doubleValue == -100)
        let shadow = try #require(style.attrs[.shadow] as? NSShadow)
        #expect(shadow.shadowOffset == CGSize(width: 100, height: 100))
        #expect(shadow.shadowBlurRadius == 100)

        let ass = """
        [Script Info]
        [V4+ Styles]
        Format: Name, MarginL, MarginR, MarginV
        Style: Default,21,22,23
        [Events]
        Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
        Dialogue: 0,0:00:01.000,0:00:02.000,Default,,NaN,Inf,-Inf,,Inherited
        Dialogue: 0,0:00:03.000,0:00:04.000,Default,,1e300,-1e300,0,,Clamped
        """
        let subtitle = KSSubtitle()
        try subtitle.parse(data: Data(ass.utf8))
        let positions = subtitle.parts.compactMap(\.textPosition)
        #expect(positions.map(\.leftMargin) == [21, 4096])
        #expect(positions.map(\.rightMargin) == [22, 0])
        #expect(positions.map(\.verticalMargin) == [23, 23])
    }

    @Test func assInlineStylesClampShadowAndObliquenessAndMapBoldToWeight() throws {
        let baseFont = try #require(NSFont(name: "Helvetica", size: 20))
        let cases: [(String, Bool, CGFloat?)] = [
            ("NaN", false, nil), ("Inf", false, nil), ("-Inf", false, nil),
            ("1e300", true, 100), ("-1e300", false, 0), ("2", true, 2),
        ]
        for (input, expectedBold, expectedShadow) in cases {
            var position = TextPosition()
            let text = "{\\b\(input)\\i\(input)\\shad\(input)}text"
                .build(textPosition: &position, attributed: [.font: baseFont])
            let attrs = text.attributes(at: 0, effectiveRange: nil)
            // ASS bold is a font weight, not a horizontal glyph stretch.
            #expect(attrs[.expansion] == nil)
            let font = try #require(attrs[.font] as? NSFont)
            #expect(font.fontDescriptor.symbolicTraits.contains(.bold) == expectedBold)
            #expect((attrs[.obliqueness] as? NSNumber)?.doubleValue == expectedStyle(for: input))
            let shadow = attrs[.shadow] as? NSShadow
            #expect(shadow?.shadowBlurRadius == expectedShadow)
            #expect(shadow?.shadowOffset.width == expectedShadow)
            #expect(shadow?.shadowOffset.height == expectedShadow)
        }
    }

    /// The old `\b` handling clamped its argument to -4...4 like an expansion.
    private func expectedStyle(for input: String) -> Double? {
        switch input {
        case "1e300": return 4
        case "-1e300": return -4
        case "2": return 2
        default: return nil
        }
    }

    @Test func timebasePositionHandlesInvalidAndOverflowingArithmetic() {
        let timebase = Timebase(num: 2, den: 1000)
        #expect(timebase.getPosition(from: 1.251) == 625)
        #expect(timebase.getPosition(from: -1.251) == -625)
        #expect(Timebase(num: 0, den: 1000).getPosition(from: 1) == 0)
        for seconds in [Double.nan, .infinity, -.infinity, .greatestFiniteMagnitude, -.greatestFiniteMagnitude] {
            #expect(timebase.getPosition(from: seconds) == 0)
        }
        #expect(timebase.getPosition(from: 1e100) == Int64.max)
        #expect(timebase.getPosition(from: -1e100) == Int64.min)
        #expect(Timebase.defaultValue.getPosition(from: Double(Int64.max)) == Int64.max)
        #expect(Timebase.defaultValue.getPosition(from: Double(Int64.min)) == Int64.min)
    }

    @Test func m3uParserKeepsEntriesWithDirectivesAndIndentedTags() throws {
        let playlist = Data("""
        #EXTM3U
        #EXTINF:-1 tvg-id="ch1",Channel One
        #EXTVLCOPT:http-user-agent=hello
        http://example.com/one.m3u8
        #EXTINF:-1,Channel Two
          #EXTVLCOPT:http-referrer=http://ref.example/
          #KODIPROP:inputstream.adaptive.license_type=clearkey
          # ordinary comment

          http://example.com/two.m3u8
        #EXTINF:-1,Missing URL
        #EXTVLCOPT:http-user-agent=dropped
        #EXTINF:-1,Channel Three
        http://example.com/three.m3u8
        """.utf8)
        let entries = playlist.parsePlaylist()
        #expect(entries.count == 3)
        #expect(entries[0].0 == "Channel One")
        #expect(entries[0].1.absoluteString == "http://example.com/one.m3u8")
        #expect(entries[0].2["http-user-agent"] == "hello")
        #expect(entries[1].0 == "Channel Two")
        #expect(entries[1].1.absoluteString == "http://example.com/two.m3u8")
        #expect(entries[1].2["http-referrer"] == "http://ref.example/")
        #expect(entries[1].2["inputstream.adaptive.license_type"] == "clearkey")
        #expect(entries[2].0 == "Channel Three")
        #expect(entries[2].1.absoluteString == "http://example.com/three.m3u8")
        #expect(entries[2].2["http-user-agent"] == nil)
    }

    @Test func audioFiltersInPlaceMutationSerializesWithConcurrentTempoUpdates() {
        let options = KSOptions()
        let tempoDone = DispatchSemaphore(value: 0)
        let editDone = DispatchSemaphore(value: 0)
        DispatchQueue.global(qos: .userInitiated).async {
            for step in 1 ... 400 {
                let rate = step.isMultiple(of: 2) ? "1.5" : "2.0"
                options.updateAudioFilters { filters in
                    var next = filters.filter { !$0.hasPrefix("atempo=") }
                    next.append("atempo=\(rate)")
                    return next
                }
            }
            tempoDone.signal()
        }
        DispatchQueue.global(qos: .userInitiated).async {
            for step in 1 ... 400 {
                if step.isMultiple(of: 2) {
                    options.audioFilters.append("dynaudnorm")
                } else {
                    options.audioFilters.removeAll { $0 == "dynaudnorm" }
                }
            }
            editDone.signal()
        }
        #expect(tempoDone.wait(timeout: .now() + 10) == .success)
        #expect(editDone.wait(timeout: .now() + 10) == .success)
        // Because `_modify` holds `audioFilterLock` across the whole in-place
        // mutation, neither the final tempo filter written by `updateAudioFilters`
        // (step 400 -> 1.5) nor the final in-place append (step 400 -> dynaudnorm)
        // can be clobbered by a stale copy.
        #expect(options.audioFilters.contains("atempo=1.5"))
        #expect(options.audioFilters.filter { $0.hasPrefix("atempo=") }.count == 1)
        #expect(options.audioFilters.contains("dynaudnorm"))
    }

    @Test func audioGraphPreservesTriggeringFrameAcrossFormatChangeAndDropsOnRejection() async throws {
        let graph = AudioGraphPlayer()
        try #require(graph.timePitchUnitForTesting != nil)
        let format48k = try #require(AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: 48_000, channels: 1, interleaved: false))
        let format44k = try #require(AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: 44_100, channels: 1, interleaved: false))
        let format32k = try #require(AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: 32_000, channels: 1, interleaved: false))

        graph.prepare(audioFormat: format48k)
        try #require(graph.callbackAudioFormatForTesting == format48k)

        let source = SwiftSafetyAudioSource([audioFrame(format: format44k, sample: 0.75)])
        graph.renderSource = source

        // First render pulls the 44.1 kHz frame, zero-fills, and queues prepare.
        let beforeSwitch = renderSamples { ioData, frames in
            graph.audioPlayerShouldInputData(ioData: ioData, numberOfFrames: frames)
        }
        #expect(beforeSwitch == [0, 0, 0, 0])
        #expect(source.frames.isEmpty)

        // Drain the queued main-thread format switch.
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(graph.callbackAudioFormatForTesting == format44k)

        // The triggering 44.1 kHz frame must be rendered on the next pass, not dropped.
        let afterSwitch = renderSamples { ioData, frames in
            graph.audioPlayerShouldInputData(ioData: ioData, numberOfFrames: frames)
        }
        #expect(afterSwitch[0] == 0.75)
        #expect(Array(afterSwitch[1...]) == [0, 0, 0])

        // If a subsequent format switch is rejected, the triggering frame must be dropped.
        source.frames = [audioFrame(format: format32k, sample: 0.5)]
        graph.failNextGraphInitializeForTesting()
        _ = renderSamples { ioData, frames in
            graph.audioPlayerShouldInputData(ioData: ioData, numberOfFrames: frames)
        }
        await withCheckedContinuation { continuation in
            DispatchQueue.main.async { continuation.resume() }
        }
        #expect(graph.callbackAudioFormatForTesting == format44k)
        let afterRejection = renderSamples { ioData, frames in
            graph.audioPlayerShouldInputData(ioData: ioData, numberOfFrames: frames)
        }
        #expect(afterRejection == [0, 0, 0, 0])
    }

    @Test func autoDeinterlaceDoesNotInsertIdetTwice() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_VIDEO
        parameters.codec_id = AV_CODEC_ID_RAWVIDEO
        parameters.field_order = AV_FIELD_TT
        parameters.width = 720
        parameters.height = 480
        let track = try #require(FFmpegAssetTrack(codecpar: parameters))

        let options = KSOptions()
        options.autoDeInterlace = true
        options.process(assetTrack: track)

        let chain = options.videoFilterChain(softwareFrame: true, additional: track.additionalVideoFilters)
        let parts = chain.split(separator: ",").map(String.init)
        #expect(parts.filter { $0.hasPrefix("idet") }.count <= 1)
        #expect(parts.filter { $0.hasPrefix("yadif") }.count == 1)

        // Even when `additional` already contains `idet`, `videoFilterChain` must not add another.
        let manualChain = options.videoFilterChain(softwareFrame: true, additional: ["idet", "transpose=clock"])
        #expect(manualChain.split(separator: ",").filter { $0.hasPrefix("idet") }.count == 1)

        // And when `options.videoFilters` already carries `idet`, `process(assetTrack:)` must not duplicate it.
        let track2 = try #require(FFmpegAssetTrack(codecpar: parameters))
        options.videoFilters = ["idet"]
        options.process(assetTrack: track2)
        let combined = options.videoFilterChain(softwareFrame: true, additional: track2.additionalVideoFilters)
        #expect(combined.split(separator: ",").filter { $0.hasPrefix("idet") }.count == 1)

        // When `process(assetTrack:)` derived `idet` first and the caller LATER adds `idet` to
        // `options.videoFilters`, `videoFilterChain` must deduplicate the derived `idet`.
        let lateOptions = KSOptions()
        lateOptions.autoDeInterlace = true
        let track3 = try #require(FFmpegAssetTrack(codecpar: parameters))
        lateOptions.process(assetTrack: track3)
        lateOptions.videoFilters = ["hflip", "idet=intl_thres=1.5"]
        for softwareFrame in [true, false] {
            let mergedFromTrack = lateOptions.videoFilterChain(
                softwareFrame: softwareFrame,
                additional: track3.additionalVideoFilters
            ).split(separator: ",").map(String.init)
            #expect(mergedFromTrack.filter { $0.hasPrefix("idet") } == ["idet=intl_thres=1.5"])
            #expect(mergedFromTrack.filter { $0.hasPrefix("yadif") }.count == 1)

            let mergedExplicit = lateOptions.videoFilterChain(
                softwareFrame: softwareFrame,
                additional: ["idet", "yadif=mode=1:parity=-1:deint=1"]
            ).split(separator: ",").map(String.init)
            #expect(mergedExplicit.filter { $0.hasPrefix("idet") } == ["idet=intl_thres=1.5"])
            #expect(mergedExplicit.filter { $0.hasPrefix("yadif") }.count == 1)
        }
    }

    @Test func filterGraphDeduplicatesIdetAfterOtherFilters() {
        let options = KSOptions()
        options.autoDeInterlace = true
        for graph in ["scale=1280:720,idet", "[in]null[tmp];[tmp] idet@scan=intl_thres=1.5[out]"] {
            options.videoFilters = [graph]
            #expect(options.videoFilterChain(softwareFrame: true) == graph)
            #expect(options.videoFilterChain(softwareFrame: false, additional: ["idet", "hflip"]) == graph + ",hflip")
        }
        options.videoFilters = ["drawtext=text='hello,idet;world'"]
        #expect(options.videoFilterChain(softwareFrame: true) == "drawtext=text='hello,idet;world',idet")
    }

    @Test func m3uParserMatchesMixedCaseDirectivesAndPreservesValues() throws {
        let playlist = Data("""
        #extm3u
        #ExtInf:-1 tvg-id="Mix1",Mixed Channel
          #extvlcopt:http-referrer=http://Ref.Example/KeepCase?Token=AbCd==
          #KodiProp:inputstream.adaptive.license_key=KeyValMixed==
          #ExtGrp:News & Sports
          http://example.com/mixed.m3u8
        #EXTINF:-1,URL-less Entry
          #extvlcopt:http-user-agent=ShouldNotLeak
          #extinf:-1,Recovered Lowercase
        http://example.com/recovered.m3u8
        """.utf8)
        let entries = playlist.parsePlaylist()
        #expect(entries.count == 2)
        #expect(entries[0].0 == "Mixed Channel")
        #expect(entries[0].1.absoluteString == "http://example.com/mixed.m3u8")
        #expect(entries[0].2["http-referrer"] == "http://Ref.Example/KeepCase?Token=AbCd==")
        #expect(entries[0].2["inputstream.adaptive.license_key"] == "KeyValMixed==")
        #expect(entries[0].2["Grp"] == "News & Sports")
        #expect(entries[1].0 == "Recovered Lowercase")
        #expect(entries[1].1.absoluteString == "http://example.com/recovered.m3u8")
        #expect(entries[1].2["http-user-agent"] == nil)
    }

    private func audioFrame(format: AVAudioFormat, sample: Float) -> AudioFrame {
        let frame = AudioFrame(dataSize: MemoryLayout<Float>.size, audioFormat: format)
        frame.numberOfSamples = 1
        frame.data[0]?.withMemoryRebound(to: Float.self, capacity: 1) { $0.pointee = sample }
        return frame
    }

    private func renderSamples(_ render: (UnsafeMutableAudioBufferListPointer, UInt32) -> Void) -> [Float] {
        var samples: [Float] = [-1, -1, -1, -1]
        samples.withUnsafeMutableBytes { bytes in
            var bufferList = AudioBufferList(mNumberBuffers: 1, mBuffers: AudioBuffer(
                mNumberChannels: 1, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress
            ))
            withUnsafeMutablePointer(to: &bufferList) {
                render(UnsafeMutableAudioBufferListPointer($0), 4)
            }
        }
        return samples
    }

    private func renderStereo(_ render: (UnsafeMutableAudioBufferListPointer, UInt32) -> Void,
                              nilRight: Bool = false) -> (left: [Float], right: [Float]) {
        var left: [Float] = [-1, -1, -1, -1]
        var right: [Float] = [-1, -1, -1, -1]
        left.withUnsafeMutableBytes { leftBytes in
            right.withUnsafeMutableBytes { rightBytes in
                let bufferList = AudioBufferList.allocate(maximumBuffers: 2)
                defer { free(bufferList.unsafeMutablePointer) }
                bufferList[0] = AudioBuffer(
                    mNumberChannels: 1, mDataByteSize: UInt32(leftBytes.count), mData: leftBytes.baseAddress
                )
                bufferList[1] = AudioBuffer(
                    mNumberChannels: 1, mDataByteSize: UInt32(rightBytes.count), mData: nilRight ? nil : rightBytes.baseAddress
                )
                render(bufferList, 4)
            }
        }
        return (left, right)
    }
}

private final class SwiftSafetyAudioSource: OutputRenderSourceDelegate {
    var frames: [AudioFrame]

    init(_ frames: [AudioFrame]) {
        self.frames = frames
    }

    func getAudioOutputRender() -> AudioFrame? { frames.isEmpty ? nil : frames.removeFirst() }
    func getVideoOutputRender(force _: Bool) -> VideoVTBFrame? { nil }
    func setAudio(time _: CMTime, position _: Int64) {}
    func setVideo(time _: CMTime, position _: Int64) {}
}
