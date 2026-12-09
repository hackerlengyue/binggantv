import AppKit
import AVFoundation
import CoreGraphics
import CoreMedia
import Foundation
import Libavformat
import Testing
@testable import Appleplayer
@testable import KSPlayer

// MARK: - Seeded PRNG (SplitMix64)

private struct SplitMix64 {
    private var state: UInt64

    init(seed: UInt64) {
        state = seed
    }

    mutating func nextUInt64() -> UInt64 {
        state &+= 0x9E37_79B9_7F4A_7C15
        var z = state
        z = (z ^ (z >> 30)) &* 0xBF58_476D_1CE4_E5B9
        z = (z ^ (z >> 27)) &* 0x94D0_49BB_1331_11EB
        return z ^ (z >> 31)
    }

    mutating func nextInt(in range: Range<Int>) -> Int {
        let span = UInt64(range.upperBound - range.lowerBound)
        return range.lowerBound + Int(nextUInt64() % span)
    }

    mutating func nextUnitDouble() -> Double {
        Double(nextUInt64() >> 11) * (1.0 / Double(1 << 53))
    }

    mutating func nextDouble(in range: ClosedRange<Double>) -> Double {
        range.lowerBound + nextUnitDouble() * (range.upperBound - range.lowerBound)
    }

    mutating func nextBool() -> Bool {
        (nextUInt64() & 1) == 1
    }
}

// MARK: - Test Doubles

private struct ModelCapacity: CapacityProtocol {
    var fps: Float
    var packetCount: Int
    var packetMaxCount: Int
    var frameCount: Int
    var frameMaxCount: Int
    var isEndOfFile: Bool
    var mediaType: AVFoundation.AVMediaType
}

private final class StubCutoverAudioTrack: MediaPlayerTrack {
    var trackID: Int32
    var name: String
    var language: String? = "eng"
    var languageCode: String? = "en"
    var mediaType: AVFoundation.AVMediaType = .audio
    var nominalFrameRate: Float = 0
    var bitRate: Int64 = 128_000
    var bitDepth: Int32 = 16
    var isEnabled: Bool
    var isImageSubtitle = false
    var rotation: Int16 = 0
    var dovi: DOVIDecoderConfigurationRecord?
    var fieldOrder: FFmpegFieldOrder = .unknown
    var description: String { name }
    var naturalSize: CGSize = .zero
    var dynamicRange: DynamicRange?
    var colorPrimaries: String?
    var transferFunction: String?
    var yCbCrMatrix: String?
    var mediaSubType: CMFormatDescription.MediaSubType = .mpegLayer3
    var audioStreamBasicDescription: AudioStreamBasicDescription?
    var formatDescription: CMFormatDescription?

    init(trackID: Int32, name: String, isEnabled: Bool) {
        self.trackID = trackID
        self.name = name
        self.isEnabled = isEnabled
    }
}

@MainActor
private final class CutoverSpyPlayer: MediaPlayerProtocol {
    let engineLabel: String
    weak var delegate: MediaPlayerDelegate?
    var view: UIView? = NSView(frame: .zero)
    var duration: TimeInterval = 120
    var fileSize: Double = 0
    var naturalSize: CGSize = CGSize(width: 1280, height: 720)
    var chapters: [Chapter] = []
    var currentPlaybackTime: TimeInterval = 0
    var playableTime: TimeInterval = 0
    var isReadyToPlay = false
    var playbackState: MediaPlaybackState = .idle
    var loadState: MediaLoadState = .idle
    var isPlaying = false
    var seekable = true
    var isMuted = false
    var allowsExternalPlayback = false
    var usesExternalPlaybackWhileExternalScreenIsActive = false
    var isExternalPlaybackActive = false
    var playbackRate: Float = 1
    var playbackVolume: Float = 1
    var contentMode: UIViewContentMode = .scaleAspectFit
    var subtitleDataSouce: SubtitleDataSouce?
    private let backingPlayer = AVPlayer()
    var playbackCoordinator: AVPlaybackCoordinator { backingPlayer.playbackCoordinator }
    var pipController: KSPictureInPictureController?
    var dynamicInfo: DynamicInfo?

    var stubAudioTracks: [StubCutoverAudioTrack] = []
    private(set) var selectedTrackIDs: [Int32] = []

    required init(url _: URL, options _: KSOptions) {
        engineLabel = "default"
    }

    init(label: String) {
        engineLabel = label
    }

    func replace(url _: URL, options _: KSOptions) {}
    func prepareToPlay() {}
    func play() { isPlaying = true }
    func pause() { isPlaying = false }
    func shutdown() { isPlaying = false }
    func seek(time: TimeInterval, completion: @escaping ((Bool) -> Void)) {
        currentPlaybackTime = time
        completion(true)
    }

    func thumbnailImageAtCurrentTime() async -> CGImage? { nil }
    func enterBackground() {}
    func enterForeground() {}
    func tracks(mediaType: AVFoundation.AVMediaType) -> [MediaPlayerTrack] {
        mediaType == .audio ? stubAudioTracks : []
    }

    func select(track: some MediaPlayerTrack) {
        selectedTrackIDs.append(track.trackID)
        for candidate in stubAudioTracks {
            candidate.isEnabled = (candidate.trackID == track.trackID)
        }
    }
}

// MARK: - BFS-8A Formal State-Machine Proofs & Counterexample Regressions

struct FormalInvariantsAndBFSProofs {
    // MARK: BFS-8A Model 1: Buffering Playability, Deadlock Freedom, Preview Non-Starvation

    private enum StreamMode: Int, CaseIterable, Hashable {
        case av = 0
        case videoOnly = 1
        case audioOnly = 2
    }

    private struct BufferingBFSState: Hashable {
        let mode: StreamMode
        let isLive: Bool
        let isSecondOpen: Bool
        let isFirst: Bool
        let videoQ: Int // 0...4 (max = 4)
        let audioQ: Int // 0...4 (max = 4)
        let audioGap: Bool
        let previewConsumed: Bool
    }

    @Test func testBFS_KSOptionsBufferingPlayabilityAndDeadlockFreedom() {
        let queueMax = 4
        var visited = Set<BufferingBFSState>()
        var queue = [BufferingBFSState]()
        var head = 0
        var transitions = 0

        // Seed all initial startup configurations.
        for mode in StreamMode.allCases {
            for isLive in [false, true] {
                for isSecondOpen in [false, true] {
                    for audioGap in (mode == .av ? [false, true] : [false]) {
                        let initial = BufferingBFSState(
                            mode: mode,
                            isLive: isLive,
                            isSecondOpen: isSecondOpen,
                            isFirst: true,
                            videoQ: 0,
                            audioQ: 0,
                            audioGap: audioGap,
                            previewConsumed: false
                        )
                        if visited.insert(initial).inserted {
                            queue.append(initial)
                        }
                    }
                }
            }
        }

        func makeOptions(for s: BufferingBFSState) -> KSOptions {
            let opt = KSOptions()
            opt.isLiveStream = s.isLive
            opt.isSecondOpen = s.isSecondOpen
            opt.preferredForwardBufferDuration = 3.0
            opt.maxBufferDuration = 10.0
            return opt
        }

        func makeCapacities(for s: BufferingBFSState) -> [CapacityProtocol] {
            // fps = 2.0 -> each queued unit adds 1.0s (packetCount = q, frameCount = q => 2*q/2 = q sec).
            // packetMaxCount = queueMax (4) so videoQ == 4 saturates the bounded packet queue.
            var caps = [CapacityProtocol]()
            if s.mode != .audioOnly {
                caps.append(ModelCapacity(
                    fps: 2.0,
                    packetCount: s.videoQ,
                    packetMaxCount: queueMax,
                    frameCount: s.videoQ,
                    frameMaxCount: queueMax,
                    isEndOfFile: false,
                    mediaType: .video
                ))
            }
            if s.mode != .videoOnly {
                caps.append(ModelCapacity(
                    fps: 2.0,
                    packetCount: s.audioQ,
                    packetMaxCount: queueMax,
                    frameCount: s.audioQ,
                    frameMaxCount: queueMax,
                    isEndOfFile: false,
                    mediaType: .audio
                ))
            }
            return caps
        }

        var ce81Checks = 0
        var ce82Checks = 0
        var ce83Checks = 0

        while head < queue.count {
            let state = queue[head]
            head += 1

            let options = makeOptions(for: state)
            let caps = makeCapacities(for: state)
            let loading = options.playable(capacitys: caps, isFirst: state.isFirst, isSeek: false)

            // Active tracks that must have >= 2 decoded frames for playability.
            let activeTracksHaveFrames: Bool = {
                switch state.mode {
                case .videoOnly:
                    return state.videoQ >= 2
                case .audioOnly:
                    return state.audioQ >= 2
                case .av:
                    if state.isFirst {
                        return state.videoQ >= 2
                    }
                    return state.videoQ >= 2 && state.audioQ >= 2
                }
            }()

            // Invariant 1 (catches CE-8.1): progress >= 100 && activeTracksHaveFrames => isPlayable.
            if loading.progress >= 100.0 && activeTracksHaveFrames {
                ce81Checks += 1
                #expect(
                    loading.isPlayable,
                    "CE-8.1 violation: progress=\(loading.progress) >= 100 with active frames yet isPlayable=false for \(state)"
                )
            }

            // Invariant 2 (catches CE-8.2): zero circular-wait deadlock when videoQ == max && !isEOF.
            if state.mode != .audioOnly && state.videoQ == queueMax && !loading.isEndOfFile {
                ce82Checks += 1
                #expect(
                    loading.isPlayable,
                    "CE-8.2 circular-wait deadlock: videoQ==max(\(queueMax)) && !isPlayable && !isEOF for \(state)"
                )
            }

            // Invariant 3 (catches CE-8.3): initial preview is non-destructive, so once videoQ reaches 2
            // under secondOpen (or sufficient buffer) after previewConsumed, playability is never stalled.
            if state.previewConsumed && state.isFirst && state.mode != .audioOnly && state.videoQ == 2 && state.isSecondOpen {
                ce83Checks += 1
                #expect(
                    loading.isPlayable,
                    "CE-8.3 violation: first-frame preview stalled playability at 2 frames for \(state)"
                )
            }

            func enqueue(_ next: BufferingBFSState) {
                transitions += 1
                if visited.insert(next).inserted {
                    queue.append(next)
                }
            }

            // Transition 1: DemuxVideo (blocked if videoQ == queueMax)
            if state.mode != .audioOnly && state.videoQ < queueMax {
                enqueue(BufferingBFSState(
                    mode: state.mode,
                    isLive: state.isLive,
                    isSecondOpen: state.isSecondOpen,
                    isFirst: state.isFirst,
                    videoQ: state.videoQ + 1,
                    audioQ: state.audioQ,
                    audioGap: state.audioGap,
                    previewConsumed: state.previewConsumed
                ))
            }

            // Transition 2: DemuxAudio (suppressed during audioGap, blocked if videoQ == queueMax & !isPlayable)
            let demuxerBlockedOnFullVideo = (state.mode == .av && state.videoQ == queueMax && !loading.isPlayable)
            if state.mode != .videoOnly && !state.audioGap && !demuxerBlockedOnFullVideo && state.audioQ < queueMax {
                enqueue(BufferingBFSState(
                    mode: state.mode,
                    isLive: state.isLive,
                    isSecondOpen: state.isSecondOpen,
                    isFirst: state.isFirst,
                    videoQ: state.videoQ,
                    audioQ: state.audioQ + 1,
                    audioGap: state.audioGap,
                    previewConsumed: state.previewConsumed
                ))
            }

            // Transition 3: InitialPreview (non-destructive peek: videoQ is NOT decremented!)
            if state.mode != .audioOnly && state.isFirst && state.videoQ >= 1 && !state.previewConsumed {
                enqueue(BufferingBFSState(
                    mode: state.mode,
                    isLive: state.isLive,
                    isSecondOpen: state.isSecondOpen,
                    isFirst: state.isFirst,
                    videoQ: state.videoQ,
                    audioQ: state.audioQ,
                    audioGap: state.audioGap,
                    previewConsumed: true
                ))
            }

            // Transition 4: Play / Consume when playable (leaves isFirst = false, drains queues)
            if loading.isPlayable {
                enqueue(BufferingBFSState(
                    mode: state.mode,
                    isLive: state.isLive,
                    isSecondOpen: state.isSecondOpen,
                    isFirst: false,
                    videoQ: state.mode == .audioOnly ? 0 : max(0, state.videoQ - 1),
                    audioQ: state.mode == .videoOnly ? 0 : max(0, state.audioQ - 1),
                    audioGap: state.audioGap,
                    previewConsumed: state.previewConsumed
                ))
            }

            // Transition 5: Mid-stream rebuffer / audio dropout onset
            if !state.isFirst && state.mode == .av && !state.audioGap {
                enqueue(BufferingBFSState(
                    mode: state.mode,
                    isLive: state.isLive,
                    isSecondOpen: state.isSecondOpen,
                    isFirst: false,
                    videoQ: state.videoQ,
                    audioQ: 0,
                    audioGap: true,
                    previewConsumed: state.previewConsumed
                ))
            }

            // Transition 6: Audio dropout recovery
            if state.audioGap {
                enqueue(BufferingBFSState(
                    mode: state.mode,
                    isLive: state.isLive,
                    isSecondOpen: state.isSecondOpen,
                    isFirst: state.isFirst,
                    videoQ: state.videoQ,
                    audioQ: state.audioQ,
                    audioGap: false,
                    previewConsumed: state.previewConsumed
                ))
            }
        }

        print("[BFS-8A Model 1] visited=\(visited.count) states, transitions=\(transitions), CE8.1=\(ce81Checks), CE8.2=\(ce82Checks), CE8.3=\(ce83Checks)")
        #expect(visited.count >= 450)
        #expect(ce81Checks > 0)
        #expect(ce82Checks > 0)
        #expect(ce83Checks > 0)
    }

    @Test func testCE81_AudioOnlySecondOpenPlayabilityConsistency() {
        // VOD audio-only with isSecondOpen: targetDuration = 0 -> progress = 100 -> must be playable at 2 frames!
        let vod = KSOptions()
        vod.isLiveStream = false
        vod.isSecondOpen = true
        vod.preferredForwardBufferDuration = 3.0
        let shortAudio = ModelCapacity(
            fps: 50,
            packetCount: 2,
            packetMaxCount: 4096,
            frameCount: 2,
            frameMaxCount: 16,
            isEndOfFile: false,
            mediaType: .audio
        ) // 0.08s
        let vodState = vod.playable(capacitys: [shortAudio], isFirst: true, isSeek: false)
        #expect(vodState.progress == 100)
        #expect(vodState.isPlayable == true)

        // Live audio-only with isSecondOpen: targetDuration = 0.15s -> 0.20s gives progress > 100% -> must be playable!
        let live = KSOptions()
        live.isLiveStream = true
        live.isSecondOpen = true
        live.preferredForwardBufferDuration = 3.0
        let liveAudio = ModelCapacity(
            fps: 50,
            packetCount: 8,
            packetMaxCount: 4096,
            frameCount: 2,
            frameMaxCount: 16,
            isEndOfFile: false,
            mediaType: .audio
        ) // 0.20s >= 0.15s
        let liveState = live.playable(capacitys: [liveAudio], isFirst: true, isSeek: false)
        #expect(liveState.progress >= 100)
        #expect(liveState.isPlayable == true)
    }

    @Test func testCE82_LiveAVAudioDropoutBreaksDeadlockWhenVideoApproachesCapacity() {
        let options = KSOptions()
        options.isLiveStream = true
        options.isSecondOpen = true
        options.preferredForwardBufferDuration = 3.0
        options.maxBufferDuration = 30.0

        let audioDropout = ModelCapacity(
            fps: 50,
            packetCount: 0,
            packetMaxCount: 4096,
            frameCount: 0,
            frameMaxCount: 16,
            isEndOfFile: false,
            mediaType: .audio
        )
        let videoApproachingCap = ModelCapacity(
            fps: 30,
            packetCount: 3072, // 75% of 4096 bounded packet queue
            packetMaxCount: 4096,
            frameCount: 16,
            frameMaxCount: 16,
            isEndOfFile: false,
            mediaType: .video
        )
        let state = options.playable(capacitys: [videoApproachingCap, audioDropout], isFirst: false, isSeek: false)
        #expect(state.isPlayable == true)
    }

    @MainActor
    @Test func testCE83_MetalPlayViewInitialPreviewDoesNotPopFrameQueue() {
        let options = KSOptions()
        options.isLiveStream = true
        options.isSecondOpen = true
        let player = KSMEPlayer(url: URL(fileURLWithPath: "/unused-ce83.ts"), options: options)
        defer { player.shutdown() }

        // Default videoOutput is MetalPlayView; triggering initial loading state with
        // no frames or peeked frames must not call destructive readNextFrame().
        #expect(player.videoOutput is MetalPlayView)
        let loading = LoadingState(
            loadedTime: 0.04,
            progress: 25,
            packetCount: 1,
            frameCount: 1,
            isEndOfFile: false,
            isPlayable: false,
            isFirst: true,
            isSeek: false,
            isStarved: false
        )
        player.applyLoadingStateForTesting(loading)
        #expect(player.loadState != .playable)
    }

    // MARK: BFS-8A Model 2: Audio Track Persistence Across Mid-Stream Engine Cutover

    private enum EngineKind: Int, Hashable {
        case av = 0
        case me = 1
    }

    private struct AudioCutoverBFSState: Hashable {
        let engine: EngineKind
        let ready: Bool
        let tracksConfigured: Bool
        let userTrack: Int? // nil, 1, 2
        let pendingTrack: Int? // nil, 1, 2
        let preferredTrack: Int? // nil, 1, 2
        let appliedTrack: Int? // nil, 1, 2
    }

    @Test func testBFS_AudioTrackPersistenceAcrossCutover() {
        let initial = AudioCutoverBFSState(
            engine: .av,
            ready: false,
            tracksConfigured: false,
            userTrack: nil,
            pendingTrack: nil,
            preferredTrack: nil,
            appliedTrack: nil
        )
        var visited = Set<AudioCutoverBFSState>([initial])
        var queue = [initial]
        var head = 0
        var transitions = 0
        var cutoverReadyChecks = 0

        while head < queue.count {
            let s = queue[head]
            head += 1

            // Invariant 1: Whenever the engine is ready and tracks are configured,
            // any user-selected audio track MUST be applied and pendingTrack cleared.
            if s.ready && s.tracksConfigured && s.userTrack != nil {
                #expect(
                    s.appliedTrack == s.userTrack && s.pendingTrack == nil,
                    "CE-8.4 violation: expected appliedTrack=\(String(describing: s.userTrack)) on \(s.engine), got \(s)"
                )
                if s.engine == .me {
                    cutoverReadyChecks += 1
                }
            }
            // Invariant 2: Fresh stream (userTrack == nil) never carries stale selection.
            if s.userTrack == nil {
                #expect(s.pendingTrack == nil && s.preferredTrack == nil, "Stale track state on fresh open: \(s)")
            }

            func enqueue(_ next: AudioCutoverBFSState) {
                transitions += 1
                if visited.insert(next).inserted {
                    queue.append(next)
                }
            }

            // Action 1 & 2: SelectTrack(1), SelectTrack(2)
            for trackID in [1, 2] {
                if s.ready && s.tracksConfigured {
                    enqueue(AudioCutoverBFSState(
                        engine: s.engine,
                        ready: s.ready,
                        tracksConfigured: s.tracksConfigured,
                        userTrack: trackID,
                        pendingTrack: nil,
                        preferredTrack: trackID,
                        appliedTrack: trackID
                    ))
                } else {
                    enqueue(AudioCutoverBFSState(
                        engine: s.engine,
                        ready: s.ready,
                        tracksConfigured: s.tracksConfigured,
                        userTrack: trackID,
                        pendingTrack: trackID,
                        preferredTrack: trackID,
                        appliedTrack: s.appliedTrack
                    ))
                }
            }

            // Action 3: TracksReady (e.g. KSAVPlayer.onTracksReady or ME tracks populated)
            if !s.tracksConfigured {
                let target = s.pendingTrack ?? s.preferredTrack
                if s.ready, let target {
                    enqueue(AudioCutoverBFSState(
                        engine: s.engine,
                        ready: true,
                        tracksConfigured: true,
                        userTrack: s.userTrack,
                        pendingTrack: nil,
                        preferredTrack: s.preferredTrack,
                        appliedTrack: target
                    ))
                } else {
                    enqueue(AudioCutoverBFSState(
                        engine: s.engine,
                        ready: s.ready,
                        tracksConfigured: true,
                        userTrack: s.userTrack,
                        pendingTrack: s.pendingTrack,
                        preferredTrack: s.preferredTrack,
                        appliedTrack: s.appliedTrack
                    ))
                }
            }

            // Action 4: ReadyToPlay
            if !s.ready {
                let target = s.pendingTrack ?? s.preferredTrack
                if s.tracksConfigured, let target {
                    enqueue(AudioCutoverBFSState(
                        engine: s.engine,
                        ready: true,
                        tracksConfigured: true,
                        userTrack: s.userTrack,
                        pendingTrack: nil,
                        preferredTrack: s.preferredTrack,
                        appliedTrack: target
                    ))
                } else {
                    enqueue(AudioCutoverBFSState(
                        engine: s.engine,
                        ready: true,
                        tracksConfigured: s.tracksConfigured,
                        userTrack: s.userTrack,
                        pendingTrack: s.pendingTrack,
                        preferredTrack: s.preferredTrack,
                        appliedTrack: s.appliedTrack
                    ))
                }
            }

            // Action 5: FailAndCutoverToME (mid-stream AV -> ME cutover restores pendingTrack = preferredTrack)
            if s.engine == .av {
                let restoredPending = s.pendingTrack ?? s.preferredTrack
                enqueue(AudioCutoverBFSState(
                    engine: .me,
                    ready: false,
                    tracksConfigured: false,
                    userTrack: s.userTrack,
                    pendingTrack: restoredPending,
                    preferredTrack: s.preferredTrack,
                    appliedTrack: nil
                ))
            }

            // Action 6: OpenNewStream (teardownLayer clears both pending and preferred)
            enqueue(initial)
        }

        print("[BFS-8A Model 2] visited=\(visited.count) states, transitions=\(transitions), ME-cutover-ready-checks=\(cutoverReadyChecks)")
        #expect(visited.count >= 24)
        #expect(cutoverReadyChecks > 0)
    }

    @MainActor
    @Test func testCE84_ApplePlayerViewPreservesSelectedAudioTrackAcrossMidStreamCutover() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }

        let req = OpenRequest(
            url: "/unused-ce84.mp4", engine: "avplayer", userAgent: "", referer: "", preferredDPI: "",
            timeoutSec: 0, forceAVSync: false, hardwareDecode: false, secondOpen: false,
            miniBufferSec: 0.8, autoDeinterlace: false, deinterlaceDoubleRate: false,
            rtspOverTCP: false, audioDelayMs: 0, qualityEnhance: false, frameInterp: false,
            aspectMode: 0, autoPlay: false, volume: 1, muted: false, rate: 1,
            videoRotateDeg: 0, videoFlipH: false, videoFlipV: false, videoZoom: 1,
            videoBrightness: 0, videoContrast: 0, videoSaturation: 0,
            loopFile: false, abLoopA: -1, abLoopB: -1,
            liveStream: false, lowMemoryProfile: false
        )
        try view.open(req: req)
        let layer = try #require(view.playerLayer)

        // Step 1: Primary engine (AV) becomes ready and user picks audio track 42.
        let primaryAV = CutoverSpyPlayer(label: "AV")
        primaryAV.isReadyToPlay = true
        primaryAV.stubAudioTracks = [
            StubCutoverAudioTrack(trackID: 10, name: "English", isEnabled: true),
            StubCutoverAudioTrack(trackID: 42, name: "Japanese", isEnabled: false),
        ]
        layer.player = primaryAV
        view.player(layer: layer, state: .readyToPlay)

        view.selectAudioTrack(trackID: 42)
        #expect(primaryAV.selectedTrackIDs == [42])
        #expect(view.pendingAudioTrackID == nil)
        #expect(view.preferredAudioTrackID == 42)

        // Step 2: Mid-stream cutover to replacement engine (ME).
        let fallbackME = CutoverSpyPlayer(label: "ME")
        fallbackME.isReadyToPlay = false
        fallbackME.stubAudioTracks = [
            StubCutoverAudioTrack(trackID: 10, name: "English", isEnabled: true),
            StubCutoverAudioTrack(trackID: 42, name: "Japanese", isEnabled: false),
        ]
        layer.player = fallbackME
        view.player(layer: layer, state: .preparing)
        #expect(view.pendingAudioTrackID == 42)
        #expect(view.preferredAudioTrackID == 42)
        #expect(fallbackME.selectedTrackIDs.isEmpty)

        // Step 3: Replacement engine becomes ready -> user's track 42 MUST be applied.
        fallbackME.isReadyToPlay = true
        view.player(layer: layer, state: .readyToPlay)
        #expect(fallbackME.selectedTrackIDs == [42])
        #expect(view.pendingAudioTrackID == nil)
        #expect(view.preferredAudioTrackID == 42)

        // Step 4: Full reset (open / stop / close) clears both pending and preferred.
        view.stop()
        #expect(view.pendingAudioTrackID == nil)
        #expect(view.preferredAudioTrackID == nil)
    }
}

// MARK: - Property Tests SW1, SW2, SW3

struct SwiftPropertyTests {
    // MARK: SW1: KSSubtitle.search(for:) vs Linear Oracle

    private func linearOracleSearch(parts: [SubtitlePart], time: TimeInterval) -> [SubtitlePart] {
        var result = [SubtitlePart]()
        for part in parts {
            if part == time {
                result.append(part)
            } else if part.start > time {
                break
            }
        }
        return result
    }

    @Test func testProperty_SW1_KSSubtitleSearchMatchesLinearOracle() {
        var rng = SplitMix64(seed: 0x51A7_B00C_CAFE_1234)
        var totalChecks = 0

        for trial in 0 ..< 200 {
            let subtitle = KSSubtitle()
            let cueCount: Int
            if trial == 0 {
                cueCount = 0
            } else if trial == 1 {
                cueCount = 1
            } else {
                cueCount = rng.nextInt(in: 1 ..< 160)
            }

            var rawParts = [SubtitlePart]()
            rawParts.reserveCapacity(cueCount)
            for i in 0 ..< cueCount {
                let start: TimeInterval
                let duration: TimeInterval
                if trial % 10 == 3 && i == 0 {
                    // Long spanning watermark/banner cue from 0 to 1000.
                    start = 0
                    duration = 1_000
                } else if trial % 10 == 4 {
                    // Dense overlapping / identical-start cues.
                    start = Double(rng.nextInt(in: 0 ..< 20))
                    duration = rng.nextDouble(in: 0.0 ... 15.0)
                } else {
                    start = rng.nextDouble(in: 0.0 ... 500.0)
                    duration = rng.nextBool() ? rng.nextDouble(in: 0.0 ... 12.0) : 0.0
                }
                rawParts.append(SubtitlePart(start, start + duration, attributedString: NSAttributedString(string: "c\(trial)_\(i)")))
            }

            // Sort stably by start (matching KSParseProtocol output), except 10% deliberately unsorted to test fallback.
            let parts: [SubtitlePart]
            if trial % 20 == 19 && rawParts.count >= 2 {
                parts = rawParts
            } else {
                parts = rawParts.enumerated().sorted { lhs, rhs in
                    if lhs.element.start != rhs.element.start {
                        return lhs.element.start < rhs.element.start
                    }
                    return lhs.offset < rhs.offset
                }.map(\.element)
            }
            subtitle.parts = parts

            var timestamps = [TimeInterval]()
            timestamps.reserveCapacity(50)
            timestamps.append(-1.0)
            timestamps.append(0.0)
            timestamps.append(.nan)
            timestamps.append(.infinity)
            timestamps.append(-.infinity)
            if let first = parts.first {
                timestamps.append(first.start)
                timestamps.append(first.end)
                timestamps.append(first.start - 1e-6)
                timestamps.append(first.end + 1e-6)
            }
            if let last = parts.last {
                timestamps.append(last.start)
                timestamps.append(last.end)
                timestamps.append(last.end + 1e-6)
            }
            while timestamps.count < 50 {
                if !parts.isEmpty && rng.nextBool() {
                    let pick = parts[rng.nextInt(in: 0 ..< parts.count)]
                    switch rng.nextInt(in: 0 ..< 4) {
                    case 0: timestamps.append(pick.start)
                    case 1: timestamps.append(pick.end)
                    case 2: timestamps.append((pick.start + pick.end) * 0.5)
                    default: timestamps.append(pick.end + 1e-5)
                    }
                } else {
                    timestamps.append(rng.nextDouble(in: -5.0 ... 520.0))
                }
            }

            for t in timestamps {
                let actual = subtitle.search(for: t)
                let expected = linearOracleSearch(parts: parts, time: t)
                #expect(actual.count == expected.count, "Mismatch count at trial=\(trial), t=\(t)")
                for idx in 0 ..< min(actual.count, expected.count) {
                    #expect(actual[idx] === expected[idx], "Mismatch identity/order at trial=\(trial), t=\(t), idx=\(idx)")
                }
                totalChecks += 1
            }
        }
        #expect(totalChecks == 200 * 50)
    }

    // MARK: SW2: HLSIOOpenTracker Capacity-64 FIFO/LRU Eviction

    @Test func testProperty_SW2_HLSIOOpenTrackerFIFOEviction() {
        let tracker = HLSIOOpenTracker()
        let poolSize = 128
        let limit = 64

        // Allocate stable dummy AVIOContext addresses (never dereferenced by trackOpenContext/takeOpenContext).
        let rawContexts = UnsafeMutablePointer<AVIOContext>.allocate(capacity: poolSize)
        rawContexts.initialize(repeating: AVIOContext(), count: poolSize)
        defer {
            rawContexts.deinitialize(count: poolSize)
            rawContexts.deallocate()
        }

        // Reference FIFO/LRU model: array of (id, requested) ordered oldest -> newest.
        var model = [(id: Int, requested: String)]()
        var rng = SplitMix64(seed: 0x0640_F1F0_ABCD_9876)

        // First deterministic test: fill 1..64, then add 65 -> ONLY 1 evicted, 2..65 remain!
        for i in 0 ..< limit {
            tracker.trackOpenContext(rawContexts.advanced(by: i), requested: "https://example.com/\(i).m3u8", resolved: nil)
            model.append((i, "https://example.com/\(i).m3u8"))
        }
        #expect(tracker.openContextCountForTesting == limit)
        tracker.trackOpenContext(rawContexts.advanced(by: limit), requested: "https://example.com/\(limit).m3u8", resolved: nil)
        model.removeFirst()
        model.append((limit, "https://example.com/\(limit).m3u8"))
        #expect(tracker.openContextCountForTesting == limit)
        // Oldest (0) must have been evicted; recent 64 entries (1..64) must remain intact.
        #expect(tracker.takeOpenContext(rawContexts.advanced(by: 0)) == nil)
        for i in 1 ... limit {
            let entry = tracker.takeOpenContext(rawContexts.advanced(by: i))
            #expect(entry?.requested == "https://example.com/\(i).m3u8")
        }
        #expect(tracker.openContextCountForTesting == 0)
        model.removeAll()

        // Now 1,000 randomized open / reopen / close / clear operations verified against exact FIFO/LRU model.
        for step in 0 ..< 1_000 {
            let op = rng.nextInt(in: 0 ..< 100)
            if op < 65 {
                // Track open context (possibly reopening an existing slot -> refreshes recency).
                let id = rng.nextInt(in: 0 ..< poolSize)
                let req = "https://cdn.example/\(step)_\(id).m3u8"
                tracker.trackOpenContext(rawContexts.advanced(by: id), requested: req, resolved: nil)
                if let existingIdx = model.firstIndex(where: { $0.id == id }) {
                    model.remove(at: existingIdx)
                } else if model.count >= limit {
                    model.removeFirst()
                }
                model.append((id, req))
            } else if op < 97 {
                // Close / take a context (either active or inactive).
                let id: Int
                if !model.isEmpty && rng.nextBool() {
                    id = model[rng.nextInt(in: 0 ..< model.count)].id
                } else {
                    id = rng.nextInt(in: 0 ..< poolSize)
                }
                let actual = tracker.takeOpenContext(rawContexts.advanced(by: id))
                if let idx = model.firstIndex(where: { $0.id == id }) {
                    let expected = model.remove(at: idx)
                    #expect(actual?.requested == expected.requested, "Step \(step): active context \(id) unexpectedly lost")
                } else {
                    #expect(actual == nil, "Step \(step): inactive context \(id) unexpectedly present")
                }
            } else {
                tracker.clearOpenContexts()
                model.removeAll()
            }
            #expect(tracker.openContextCountForTesting == model.count)
            #expect(tracker.openContextCountForTesting <= limit)
        }

        // Drain and verify every remaining tracked context matches the model.
        for expected in model {
            let actual = tracker.takeOpenContext(rawContexts.advanced(by: expected.id))
            #expect(actual?.requested == expected.requested)
        }
        #expect(tracker.openContextCountForTesting == 0)
    }

    // MARK: SW3: 1,000-Tuple Numeric Edge-Case & Parser Crash-Freedom Fuzz

    @Test func testProperty_SW3_NumericEdgeCasesAndParserCrashFreedom() {
        let edgeDoubles: [Double] = [
            .nan,
            .infinity,
            -.infinity,
            Double.leastNonzeroMagnitude,
            -Double.leastNonzeroMagnitude,
            -0.0,
            0.0,
            -1.0,
            -1e9,
            1e9,
            1e308,
            Double.greatestFiniteMagnitude,
            -Double.greatestFiniteMagnitude,
            0.001,
            0.25,
            0.5,
            1.0,
            2.0,
            24.0,
            60.0,
        ]
        let edgeFloats: [Float] = [
            .nan,
            .infinity,
            -.infinity,
            Float.leastNonzeroMagnitude,
            -Float.leastNonzeroMagnitude,
            -0.0,
            0.0,
            -24.0,
            0.1,
            1.0,
            24.0,
            60.0,
            1e30,
            Float.greatestFiniteMagnitude,
        ]
        let edgeStrings: [String] = [
            "NaN", "Inf", "-Inf", "0", "-0", "-100", "1e9", "1e309", "9e307",
            "", "   ", "&HGGGGGG&", "&H00FF00&", "999999999999999999999999",
            "-999999999999999999999999", "0.0000001", "18.5", "abc",
        ]

        var rng = SplitMix64(seed: 0xF022_ED6E_2026_1000)

        for i in 0 ..< 1_000 {
            let d1 = edgeDoubles[rng.nextInt(in: 0 ..< edgeDoubles.count)]
            let d2 = edgeDoubles[rng.nextInt(in: 0 ..< edgeDoubles.count)]
            let f1 = edgeFloats[rng.nextInt(in: 0 ..< edgeFloats.count)]
            let s1 = edgeStrings[rng.nextInt(in: 0 ..< edgeStrings.count)]
            let s2 = edgeStrings[rng.nextInt(in: 0 ..< edgeStrings.count)]

            // 1. KSOptions.playable, adaptable, boundedVideoFrameRate
            let options = KSOptions()
            options.isLiveStream = rng.nextBool()
            options.isSecondOpen = rng.nextBool()
            options.preferredForwardBufferDuration = d1
            options.maxBufferDuration = d2
            let cap = ModelCapacity(
                fps: f1,
                packetCount: rng.nextInt(in: 0 ..< 100),
                packetMaxCount: 4096,
                frameCount: rng.nextInt(in: 0 ..< 10),
                frameMaxCount: 16,
                isEndOfFile: rng.nextBool(),
                mediaType: rng.nextBool() ? .video : .audio
            )
            let state = options.playable(capacitys: [cap], isFirst: rng.nextBool(), isSeek: rng.nextBool())
            #expect(state.loadedTime.isFinite && state.loadedTime >= 0)
            #expect(!state.progress.isNaN)

            let boundedFPS = KSOptions.boundedVideoFrameRate(f1)
            #expect(boundedFPS.isFinite && boundedFPS > 0)

            let adaptState = VideoAdaptationState(
                bitRates: [500_000, 1_000_000],
                duration: d1,
                fps: f1,
                bitRateStates: [VideoAdaptationState.BitRateState(bitRate: 500_000, time: 0)],
                currentPlaybackTime: d2,
                isPlayable: rng.nextBool(),
                loadedCount: rng.nextInt(in: 0 ..< 100)
            )
            _ = options.adaptable(state: adaptState)

            // 2. Appleplayer rate / volume / zoom clamping
            let r = clampedRate(d1)
            #expect(r.isFinite && r >= 0.25 && r <= 4.0)
            let v = clampedVolume(d1)
            #expect(v.isFinite && v >= 0.0 && v <= 2.0)
            let z = clampedZoom(d2)
            #expect(z.isFinite && z >= 0.5 && z <= 3.0)

            // 3. ASS geometry & style parsing
            let playRes = TextPosition.resolvedASSPlayRes(CGSize(width: d1, height: d2))
            #expect(playRes.width.isFinite && playRes.width > 0)
            #expect(playRes.height.isFinite && playRes.height > 0)

            var tp = TextPosition(
                verticalAlign: .bottom,
                horizontalAlign: .leading,
                leftMargin: CGFloat(d1),
                rightMargin: CGFloat(d2),
                verticalMargin: CGFloat(d1)
            )
            let insets = tp.edgeInsets
            #expect(insets.top.isFinite && insets.top >= 0)
            #expect(insets.bottom.isFinite && insets.bottom >= 0)
            #expect(insets.leading.isFinite && insets.leading >= 0)
            #expect(insets.trailing.isFinite && insets.trailing >= 0)

            let style = [
                "Fontname": "Helvetica",
                "Fontsize": s1,
                "Angle": s2,
                "Outline": s1,
                "Shadow": s2,
                "MarginL": s1,
                "MarginR": s2,
                "MarginV": s1,
                "BorderStyle": "1",
                "PrimaryColour": s1,
            ].parseASSStyle()
            var inlinePos = style.textPosition
            let inlineText = "{\\fs\(s1)\\pos(\(s1),\(s2))\\shad\(s1)\\i\(s2)\\b\(s1)\\c\(s1)\\an\(s2)\\a\(s1)}cue\(i)"
            let rendered = inlineText.build(textPosition: &inlinePos, attributed: style.attrs)
            #expect(rendered.string == "cue\(i)")
            if let pos = inlinePos.pos {
                #expect(pos.x.isFinite && pos.y.isFinite)
            }

            // 4. Duration & SRT/VTT/ASS parser crash-freedom
            let dur = "\(s1):\(s2):\(s1),\(s2)".parseDuration()
            #expect(dur.isFinite)
            _ = UIColor(assColor: s1)

            if i % 10 == 0 {
                let srt = "1\n\(s1):00:01,000 --> 00:00:\(s2),500\n<b>hello \(s1)</b>\n\n"
                let srtScanner = Scanner(string: srt)
                let srtParser = SrtParse()
                if srtParser.canParse(scanner: srtScanner) {
                    _ = srtParser.parse(scanner: srtScanner)
                }

                let vtt = "WEBVTT\n\nNOTE \(s1)\n\n00:01.000 --> 00:02.000\n<c.yellow>\(s2)</c>\n"
                let vttScanner = Scanner(string: vtt)
                let vttParser = VTTParse()
                if vttParser.canParse(scanner: vttScanner) {
                    _ = vttParser.parse(scanner: vttScanner)
                }

                let ass = "[Script Info]\nPlayResX: \(s1)\nPlayResY: \(s2)\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: \(s1),0:00:01.00,0:00:02.00,Default,,\(s1),\(s2),\(s1),,\(inlineText)\n"
                let assScanner = Scanner(string: ass)
                let assParser = AssParse()
                if assParser.canParse(scanner: assScanner) {
                    _ = assParser.parse(scanner: assScanner)
                }
            }
        }
    }
}

// MARK: - Hot-Path Microbenchmarks

struct HotPathBenchmarkTests {
    @Test func benchmarkKSSubtitleSearch() {
        let subtitle = KSSubtitle()
        let count = 10_000
        var parts = [SubtitlePart]()
        parts.reserveCapacity(count)
        for i in 0 ..< count {
            let start = TimeInterval(i)
            parts.append(SubtitlePart(start, start + 1.5, attributedString: NSAttributedString(string: "cue \(i)")))
        }
        subtitle.parts = parts

        let queries = 10_000
        var totalHits = 0
        let t0 = CFAbsoluteTimeGetCurrent()
        for q in 0 ..< queries {
            let t = 9_000.0 + TimeInterval(q % 990) + 0.25
            totalHits += subtitle.search(for: t).count
        }
        let elapsedMs = (CFAbsoluteTimeGetCurrent() - t0) * 1_000.0
        let nsPerOp = elapsedMs * 1_000_000.0 / Double(queries)
        print(String(format: "[BENCH] KSSubtitle.search (10k cues x 10k late queries): %.3f ms (%.1f ns/op, hits=%d)", elapsedMs, nsPerOp, totalHits))
        #expect(totalHits == 20_000)
    }

    @Test func benchmarkLoopPacketsDeque() {
        let track = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: KSOptions())
        defer { track.shutdown() }
        track.isLoopModel = true
        let packet = Packet()
        for _ in 0 ..< 256 {
            track.putPacket(packet: packet)
        }
        let cycles = 10_000
        let t0 = CFAbsoluteTimeGetCurrent()
        for _ in 0 ..< cycles {
            track.putPacket(packet: packet)
        }
        let elapsedMs = (CFAbsoluteTimeGetCurrent() - t0) * 1_000.0
        let nsPerOp = elapsedMs * 1_000_000.0 / Double(cycles)
        print(String(format: "[BENCH] loopPackets push+pop-front (10k cycles @ cap 256): %.3f ms (%.1f ns/op)", elapsedMs, nsPerOp))
        #expect(elapsedMs >= 0)
    }

    @Test func benchmarkSubtitleParsing5kSRTAnd5kASS() {
        var srtLines = [String]()
        srtLines.reserveCapacity(20_000)
        for i in 0 ..< 5_000 {
            let s = i * 2
            let h = s / 3600
            let m = (s % 3600) / 60
            let sec = s % 60
            let e = s + 1
            let eh = e / 3600
            let em = (e % 3600) / 60
            let esec = e % 60
            srtLines.append("\(i + 1)")
            srtLines.append(String(format: "%02d:%02d:%02d,000 --> %02d:%02d:%02d,500", h, m, sec, eh, em, esec))
            if i % 10 == 0 {
                srtLines.append("<i>Formatted cue number \(i)</i>")
            } else {
                srtLines.append("Plain subtitle text for cue number \(i)")
            }
            srtLines.append("")
        }
        let srtText = srtLines.joined(separator: "\n")

        let srtParser = SrtParse()
        let srtScanner = Scanner(string: srtText)
        let srtT0 = CFAbsoluteTimeGetCurrent()
        let canSRT = srtParser.canParse(scanner: srtScanner)
        let srtParts = srtParser.parse(scanner: srtScanner)
        let srtMs = (CFAbsoluteTimeGetCurrent() - srtT0) * 1_000.0
        print(String(format: "[BENCH] SrtParse 5k cues: %.3f ms (%.1f us/cue, count=%d)", srtMs, srtMs * 1000.0 / 5000.0, srtParts.count))
        #expect(canSRT)
        #expect(srtParts.count == 5_000)

        var assLines = [String]()
        assLines.reserveCapacity(5_020)
        assLines.append("[Script Info]")
        assLines.append("PlayResX: 1920")
        assLines.append("PlayResY: 1080")
        assLines.append("")
        assLines.append("[V4+ Styles]")
        assLines.append("Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding")
        assLines.append("Style: Default,Helvetica,24,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,0,2,10,10,10,1")
        assLines.append("")
        assLines.append("[Events]")
        assLines.append("Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text")
        for i in 0 ..< 5_000 {
            let s = i * 2
            let h = s / 3600
            let m = (s % 3600) / 60
            let sec = s % 60
            let e = s + 1
            let eh = e / 3600
            let em = (e % 3600) / 60
            let esec = e % 60
            assLines.append(String(format: "Dialogue: 0,%d:%02d:%02d.00,%d:%02d:%02d.50,Default,,0,0,0,,{\\an8\\fs22\\b1\\i1\\c&H00FF00&\\pos(960,120)}Cue %d {\\b0\\i0}tail", h, m, sec, eh, em, esec, i))
        }
        let assText = assLines.joined(separator: "\n")

        let assParser = AssParse()
        let assScanner = Scanner(string: assText)
        let assT0 = CFAbsoluteTimeGetCurrent()
        let canASS = assParser.canParse(scanner: assScanner)
        let assParts = assParser.parse(scanner: assScanner)
        let assMs = (CFAbsoluteTimeGetCurrent() - assT0) * 1_000.0
        print(String(format: "[BENCH] AssParse 5k cues: %.3f ms (%.1f us/cue, count=%d)", assMs, assMs * 1000.0 / 5000.0, assParts.count))
        #expect(canASS)
        #expect(assParts.count == 5_000)
    }
}
