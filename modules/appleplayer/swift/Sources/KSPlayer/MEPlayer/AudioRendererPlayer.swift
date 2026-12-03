//
//  AudioRendererPlayer.swift
//  KSPlayer
//
//  Created by kintan on 2022/12/2.
//

import AVFoundation
import Foundation

public class AudioRendererPlayer: AudioOutput {
    public var playbackRate: Float {
        get { serializationQueue.sync { desiredRate } }
        set {
            // A NaN or non-positive rate makes AVSampleBufferRenderSynchronizer
            // drop to zero and never resume; ignore it but keep the last rate.
            guard newValue.isFinite, newValue > 0 else {
                KSLog("[audio] ignoring invalid playbackRate \(newValue)")
                return
            }
            serializationQueue.sync {
                desiredRate = newValue
                if isPlaying, !needsAnchor {
                    synchronizer.rate = newValue
                }
            }
        }
    }

    public var volume: Float {
        get {
            renderer.volume
        }
        set {
            // The renderer's hardware volume tops out at 100%; louder levels
            // come from softwareGain below.
            renderer.volume = min(1, max(0, newValue))
        }
    }

    /// softwareGain scales PCM above the renderer's 100% volume ceiling. Reads
    /// and writes are serialized with the enqueue path.
    public var softwareGain: Float {
        get { serializationQueue.sync { desiredSoftwareGain } }
        set { serializationQueue.sync { desiredSoftwareGain = newValue.isFinite ? max(1, min(2, newValue)) : 1 } }
    }

    public var isMuted: Bool {
        get {
            renderer.isMuted
        }
        set {
            renderer.isMuted = newValue
        }
    }

    public var renderSource: OutputRenderSourceDelegate? {
        get { serializationQueue.sync { source } }
        set { serializationQueue.sync { source = newValue } }
    }

    private weak var source: OutputRenderSourceDelegate?
    private var periodicTimeObserver: Any?
    let renderer = AVSampleBufferAudioRenderer()
    private let synchronizer = AVSampleBufferRenderSynchronizer()
    private let serializationQueue = DispatchQueue(label: "ks.player.serialization.queue")
    private var desiredRate: Float = 1
    private var desiredSoftwareGain: Float = 1
    private var isPlaying = false
    private var needsAnchor = true
    private var pendingFrame: AudioFrame?
    private var retryWorkItem: DispatchWorkItem?

    public required init() {
        synchronizer.addRenderer(renderer)
        if #available(macOS 11.3, iOS 14.5, tvOS 14.5, *) {
            synchronizer.delaysRateChangeUntilHasSufficientMediaData = false
        }
//        if #available(tvOS 15.0, iOS 15.0, macOS 12.0, *) {
//            renderer.allowedAudioSpatializationFormats = .monoStereoAndMultichannel
//        }
    }

    public func prepare(audioFormat: AVAudioFormat) {
        #if !os(macOS)
        try? AVAudioSession.sharedInstance().setPreferredOutputNumberOfChannels(Int(audioFormat.channelCount))
        KSLog("[audio] set preferredOutputNumberOfChannels: \(audioFormat.channelCount)")
        #endif
    }

    public func play() {
        serializationQueue.sync {
            renderer.stopRequestingMediaData()
            isPlaying = true
            if !needsAnchor {
                synchronizer.rate = desiredRate
            }
            renderer.requestMediaDataWhenReady(on: serializationQueue) { [weak self] in
                self?.request()
            }
            if periodicTimeObserver == nil {
                periodicTimeObserver = synchronizer.addPeriodicTimeObserver(forInterval: CMTime(seconds: 0.01), queue: serializationQueue) { [weak self] time in
                    guard let self, self.isPlaying, !self.needsAnchor else { return }
                    self.source?.setAudio(time: time, position: -1)
                }
            }
        }
    }

    public func pause() {
        serializationQueue.sync {
            isPlaying = false
            cancelRetry()
            synchronizer.rate = 0
            renderer.stopRequestingMediaData()
            removePeriodicTimeObserver()
        }
    }

    private func removePeriodicTimeObserver() {
        if let periodicTimeObserver {
            synchronizer.removeTimeObserver(periodicTimeObserver)
            self.periodicTimeObserver = nil
        }
    }

    deinit {
        cancelRetry()
        // The synchronizer delivers to a `[weak self]` block, but an observer
        // left registered after deallocation still keeps its queue alive.
        removePeriodicTimeObserver()
        renderer.stopRequestingMediaData()
    }

    public func flush() {
        serializationQueue.sync {
            cancelRetry()
            synchronizer.rate = 0
            pendingFrame = nil
            needsAnchor = true
            renderer.flush()
            scheduleRetry()
        }
    }

    private func scheduleRetry() {
        guard isPlaying, retryWorkItem == nil else { return }
        let retry = DispatchWorkItem { [weak self] in
            guard let self else { return }
            self.retryWorkItem = nil
            self.request()
        }
        retryWorkItem = retry
        serializationQueue.asyncAfter(deadline: .now() + .milliseconds(15), execute: retry)
    }

    private func cancelRetry() {
        retryWorkItem?.cancel()
        retryWorkItem = nil
    }

    private func request() {
        while renderer.isReadyForMoreMediaData, isPlaying {
            let first = pendingFrame ?? source?.getAudioOutputRender()
            pendingFrame = nil
            guard let first else {
                // The renderer can stay ready while the decoder refills without sending another callback.
                scheduleRetry()
                return
            }
            guard first.numberOfSamples > 0 else { continue }
            var frames = [first]
            let samplesPerBatch = Int(exactly: (first.sampleRate / 20).rounded(.down)) ?? 0
            let extraFrames = max(0, samplesPerBatch / Int(first.numberOfSamples) - 2)
            for _ in 0 ..< extraFrames {
                guard let next = source?.getAudioOutputRender() else { break }
                guard next.numberOfSamples > 0 else { continue }
                guard next.audioFormat == first.audioFormat, next.presentationOffset == first.presentationOffset else {
                    pendingFrame = next
                    break
                }
                frames.append(next)
            }
            if frames.count > 1, let merged = AudioFrame(array: frames) {
                frames = [merged]
            }
            for frame in frames {
                frame.applySoftwareGain(desiredSoftwareGain)
                guard let sampleBuffer = frame.toCMSampleBuffer() else { continue }
                let channelCount = frame.channelCount
                renderer.audioTimePitchAlgorithm = channelCount > 2 ? .spectral : .timeDomain
                renderer.enqueue(sampleBuffer)
                cancelRetry()
                if needsAnchor {
                    // Wait for a real sample before starting the clock. Live inputs can begin at any PTS.
                    needsAnchor = false
                    synchronizer.setRate(desiredRate, time: frame.presentationTime)
                    source?.setAudio(time: frame.presentationTime, position: -1)
                }
                #if !os(macOS)
                if AVAudioSession.sharedInstance().preferredInputNumberOfChannels != channelCount {
                    try? AVAudioSession.sharedInstance().setPreferredOutputNumberOfChannels(Int(channelCount))
                }
                #endif
            }
        }
    }
}
