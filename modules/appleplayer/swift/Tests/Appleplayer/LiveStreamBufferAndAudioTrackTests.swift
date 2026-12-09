import AVFoundation
import CoreGraphics
import Foundation
import Testing
@testable import Appleplayer
@testable import KSPlayer

@MainActor
@Suite(.mediaFixture)
struct LiveStreamBufferAndAudioTrackTests {
    @Test func liveStreamHintPreservesLiveClassificationWithPositiveDuration() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }

        try view.open(req: makeRequest(liveStream: true))
        let options = try #require(view.playerLayer?.options)
        #expect(options.explicitLiveStream == true)
        #expect(options.isLiveStream == true)

        // Sliding-window live HLS reports a positive window duration (e.g. 24s)
        // in FFmpeg; MEPlayerItem must preserve the explicit live hint.
        #expect(MEPlayerItem.resolveIsLiveStream(explicitLive: options.explicitLiveStream, duration: 24.0, isSeekable: true) == true)
        // Finite VOD with positive duration and seekable IO stays VOD.
        #expect(MEPlayerItem.resolveIsLiveStream(explicitLive: false, duration: 120.0, isSeekable: true) == false)
        // Zero duration or unseekable streams remain live.
        #expect(MEPlayerItem.resolveIsLiveStream(explicitLive: false, duration: 0, isSeekable: true) == true)
        #expect(MEPlayerItem.resolveIsLiveStream(explicitLive: false, duration: 30.0, isSeekable: false) == true)
    }

    @Test func reusedOptionsRetryResetsInferredLiveStatusButPreservesExplicitLiveHint() throws {
        // Without an explicit live hint, an inferred live classification from a
        // failed/partial first attempt must not stick when the same KSOptions
        // instance is reused on a retry that reports positive duration and seekable IO.
        let vodOptions = KSOptions()
        #expect(vodOptions.explicitLiveStream == false)
        #expect(vodOptions.isLiveStream == false)

        let firstAttempt = MEPlayerItem.updateLiveStreamClassification(
            options: vodOptions,
            duration: 0,
            isSeekable: false
        )
        #expect(firstAttempt == true)
        #expect(vodOptions.isLiveStream == true)
        #expect(vodOptions.explicitLiveStream == false)

        let retryAttempt = MEPlayerItem.updateLiveStreamClassification(
            options: vodOptions,
            duration: 120.0,
            isSeekable: true
        )
        #expect(retryAttempt == false)
        #expect(vodOptions.isLiveStream == false)

        // With an explicit live hint (e.g. caller requested liveStream == true),
        // the live classification must persist across retries even when the
        // stream reports a positive sliding-window duration and seekable IO.
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        try view.open(req: makeRequest(liveStream: true))
        let liveOptions = try #require(view.playerLayer?.options)
        #expect(liveOptions.explicitLiveStream == true)
        #expect(liveOptions.isLiveStream == true)

        #expect(MEPlayerItem.updateLiveStreamClassification(
            options: liveOptions,
            duration: 0,
            isSeekable: false
        ) == true)
        #expect(MEPlayerItem.updateLiveStreamClassification(
            options: liveOptions,
            duration: 24.0,
            isSeekable: true
        ) == true)
        #expect(liveOptions.isLiveStream == true)
    }

    @Test func avPlayerForwardBufferDurationDefaultsToAutomaticAndCapsUnderLowMemory() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }

        // Default SecondOpen with 0.5s KSMEPlayer miniBufferSec must leave
        // AVPlayerItem.preferredForwardBufferDuration at 0 (automatic).
        try view.open(req: makeRequest(
            engine: "avplayer",
            secondOpen: true,
            miniBufferSec: 0.5,
            liveStream: true,
            lowMemoryProfile: false
        ))
        let defaultOptions = try #require(view.playerLayer?.options)
        #expect(defaultOptions.preferredForwardBufferDuration == 0.5)
        #expect(defaultOptions.avPlayerForwardBufferDuration == 0)
        if let avPlayer = view.playerLayer?.player as? KSAVPlayer {
            #expect(avPlayer.player.currentItem?.preferredForwardBufferDuration ?? 0 == 0)
        }

        // Low-memory split-screen profile without secondOpen caps AVPlayer
        // forward buffer to 3.0s and constrains KSMEPlayer buffer, probesize,
        // threads, and frame capacity.
        try view.open(req: makeRequest(
            url: "http://example.test/live.m3u8",
            engine: "ksplayer",
            secondOpen: false,
            miniBufferSec: 0.5,
            liveStream: true,
            lowMemoryProfile: true
        ))
        let lowMemOptions = try #require(view.playerLayer?.options)
        #expect(lowMemOptions.avPlayerForwardBufferDuration == 3.0)
        #expect(lowMemOptions.maxBufferDuration <= 4.0)
        #expect(lowMemOptions.probesize == 2_000_000)
        #expect((lowMemOptions.formatContextOptions["probesize"] as? Int) == 2_000_000)
        #expect((lowMemOptions.decoderOptions["threads"] as? String) == "2")
        let size4K = CGSize(width: 3840, height: 2160)
        #expect(lowMemOptions.videoFrameMaxCount(fps: 60, naturalSize: size4K, isLive: true) <= 4)
        #expect(lowMemOptions.videoFrameMaxCount(fps: 60, naturalSize: size4K, isLive: false) <= 4)

        // Low-memory profile with secondOpen caps AVPlayer forward buffer to 1.0s
        // so split-screen startup does not hoard 3.0s upfront, and preserves the
        // 1 MB fast-start probesize budget instead of raising it back to 2 MB.
        try view.open(req: makeRequest(
            url: "http://example.test/live.m3u8",
            engine: "avplayer",
            secondOpen: true,
            miniBufferSec: 3.0,
            liveStream: true,
            lowMemoryProfile: true
        ))
        let lowMemSecondOpenOptions = try #require(view.playerLayer?.options)
        #expect(lowMemSecondOpenOptions.avPlayerForwardBufferDuration == 1.0)
        #expect(lowMemSecondOpenOptions.probesize == 1_000_000)
        #expect((lowMemSecondOpenOptions.formatContextOptions["probesize"] as? Int) == 1_000_000)
        if let avPlayer = view.playerLayer?.player as? KSAVPlayer {
            #expect(avPlayer.player.automaticallyWaitsToMinimizeStalling == true)
            #expect(avPlayer.player.currentItem?.preferredForwardBufferDuration ?? 1.0 == 1.0)
        }
    }

    @Test func secondOpenNetworkStreamUsesFastDemuxProbeOptionsAndKeepsLocalFilesUnchanged() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }

        try view.open(req: makeRequest(
            url: "http://example.test/live.ts",
            engine: "ksplayer",
            secondOpen: true,
            miniBufferSec: 3.0,
            liveStream: true,
            lowMemoryProfile: false
        ))
        let networkOptions = try #require(view.playerLayer?.options)
        #expect(networkOptions.probesize == 1_000_000)
        #expect(networkOptions.maxAnalyzeDuration == 600_000)
        #expect(networkOptions.nobuffer == false)
        #expect((networkOptions.formatContextOptions["fpsprobesize"] as? Int) == 4)
        #expect((networkOptions.formatContextOptions["scan_all_pmts"] as? Int) == 0)

        try view.open(req: makeRequest(
            url: "/unused.mp4",
            engine: "ksplayer",
            secondOpen: true,
            miniBufferSec: 3.0,
            liveStream: false,
            lowMemoryProfile: false
        ))
        let localOptions = try #require(view.playerLayer?.options)
        #expect(localOptions.probesize == nil)
        #expect(localOptions.formatContextOptions["fpsprobesize"] == nil)
    }

    @Test func preReadyAudioTrackSelectionAppliesOnReadyToPlayAndClearsOnLifecycleReset() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }

        try view.open(req: makeRequest(engine: "avplayer"))
        let layer = try #require(view.playerLayer)
        let spy = AudioTrackSpyPlayer(url: layer.url, options: layer.options)
        let track1 = StubAudioTrack(trackID: 10, name: "Track 1", isEnabled: true)
        let track2 = StubAudioTrack(trackID: 42, name: "Track 2", isEnabled: false)
        spy.stubAudioTracks = [track1, track2]
        layer.player = spy

        // Before readyToPlay, selectAudioTrack must defer rather than drop.
        #expect(spy.isReadyToPlay == false)
        view.selectAudioTrack(trackID: 42)
        #expect(view.pendingAudioTrackID == 42)
        #expect(spy.selectedTrackIDs.isEmpty)

        // Reaching .readyToPlay applies the pending track and clears the slot.
        spy.isReadyToPlay = true
        view.player(layer: layer, state: .readyToPlay)
        #expect(view.pendingAudioTrackID == nil)
        #expect(spy.selectedTrackIDs == [42])

        // Lifecycle transitions (open, stop, close) must clear any pending ID.
        spy.isReadyToPlay = false
        view.selectAudioTrack(trackID: 99)
        #expect(view.pendingAudioTrackID == 99)
        try view.open(req: makeRequest(engine: "avplayer"))
        #expect(view.pendingAudioTrackID == nil)

        view.selectAudioTrack(trackID: 77)
        #expect(view.pendingAudioTrackID == 77)
        view.stop()
        #expect(view.pendingAudioTrackID == nil)

        view.selectAudioTrack(trackID: 88)
        #expect(view.pendingAudioTrackID == 88)
        try view.close()
        #expect(view.pendingAudioTrackID == nil)
    }

    @Test func emptyTrackListDuringReadyToPlayPreservesPendingAudioTrackUntilTracksArrive() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }

        try view.open(req: makeRequest(engine: "avplayer"))
        let layer = try #require(view.playerLayer)
        let spy = AudioTrackSpyPlayer(url: layer.url, options: layer.options)
        spy.isReadyToPlay = true
        spy.stubAudioTracks = []
        layer.player = spy

        // Even if the engine transiently reports readyToPlay while its track
        // list is empty, selectAudioTrack must preserve the pending ID until a
        // matching track is actually found and selected.
        view.selectAudioTrack(trackID: 42)
        #expect(view.pendingAudioTrackID == 42)
        #expect(spy.selectedTrackIDs.isEmpty)

        // A newer selection overwrites the previous pending ID.
        view.selectAudioTrack(trackID: 43)
        #expect(view.pendingAudioTrackID == 43)

        // A readyToPlay callback while tracks are still missing preserves it.
        view.player(layer: layer, state: .readyToPlay)
        #expect(view.pendingAudioTrackID == 43)

        // Once the matching track arrives on readyToPlay, it is applied and cleared.
        spy.stubAudioTracks = [
            StubAudioTrack(trackID: 10, name: "English", isEnabled: true),
            StubAudioTrack(trackID: 43, name: "Spanish", isEnabled: false),
        ]
        view.player(layer: layer, state: .readyToPlay)
        #expect(view.pendingAudioTrackID == nil)
        #expect(spy.selectedTrackIDs == [43])
    }

    @Test func avPlayerItemCutoverPreservesAudioTrackSelectionUntilReplacementIsReady() async throws {
        let fixtureURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/ungrouped-audio.mp4")

        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }

        try view.open(req: makeRequest(url: fixtureURL.path, engine: "avplayer"))
        let layer = try #require(view.playerLayer)
        let avPlayer = try #require(layer.player as? KSAVPlayer)
        layer.prepareToPlay()
        try await waitUntil("initial two-track AVPlayer item ready") {
            avPlayer.isReadyToPlay && avPlayer.tracks(mediaType: .audio).count == 2
        }

        let initialTracks = avPlayer.tracks(mediaType: .audio)
        let firstTrackID = initialTracks[0].trackID
        let secondTrackID = initialTracks[1].trackID
        #expect(firstTrackID != secondTrackID)
        #expect(initialTracks[0].isEnabled == true)
        #expect(initialTracks[1].isEnabled == false)

        // Replace the underlying AVPlayerItem directly to reproduce the cutover
        // window where observer(playerItem:) clears tracks before the replacement
        // finishes loading its .audible/.legible media groups.
        let replacementItem = AVPlayerItem(url: fixtureURL)
        avPlayer.player.replaceCurrentItem(with: replacementItem)

        // Wait until KSAVPlayer observes the cutover and clears tracks.
        try await waitUntil("KSAVPlayer cutover resets readiness and clears tracks") {
            avPlayer.player.currentItem === replacementItem &&
                !avPlayer.isReadyToPlay &&
                avPlayer.tracks(mediaType: .audio).isEmpty
        }

        // Selecting track 2 during the cutover gap must defer rather than drop.
        view.selectAudioTrack(trackID: Int(secondTrackID))
        #expect(view.pendingAudioTrackID == Int(secondTrackID))

        // Once the replacement item completes readyToPlay + media group loading,
        // track 2 must be selected and pendingAudioTrackID cleared.
        try await waitUntil("replacement AVPlayer item ready with track 2 selected") {
            guard avPlayer.player.currentItem === replacementItem,
                  avPlayer.isReadyToPlay else { return false }
            let tracks = avPlayer.tracks(mediaType: .audio)
            return tracks.count == 2 &&
                tracks.first(where: { $0.trackID == secondTrackID })?.isEnabled == true &&
                tracks.first(where: { $0.trackID == firstTrackID })?.isEnabled == false &&
                view.pendingAudioTrackID == nil
        }
    }

    @Test func avPlayerPreObserverItemCutoverPreservesPendingAudioTrackSelection() async throws {
        // Test both grouped/alternate-audio media (variants.mp4) and ungrouped
        // container tracks (ungrouped-audio.mp4) across the exact pre-observer
        // cutover window where AVPlayer.currentItem has changed BEFORE
        // KSAVPlayer.observer(playerItem:) has executed on the main thread.
        for fixtureName in ["variants.mp4", "ungrouped-audio.mp4"] {
            let fixtureURL = URL(fileURLWithPath: #filePath)
                .deletingLastPathComponent()
                .deletingLastPathComponent()
                .appendingPathComponent("Fixtures/\(fixtureName)")

            let view = ApplePlayerView(frame: .zero)
            defer { try? view.close() }

            try view.open(req: makeRequest(url: fixtureURL.path, engine: "avplayer"))
            let layer = try #require(view.playerLayer)
            let avPlayer = try #require(layer.player as? KSAVPlayer)
            avPlayer.player.appliesMediaSelectionCriteriaAutomatically = false
            layer.prepareToPlay()
            try await waitUntil("\(fixtureName): initial two-track AVPlayer item ready") {
                avPlayer.isReadyToPlay && avPlayer.tracks(mediaType: .audio).count == 2
            }

            let initialTracks = avPlayer.tracks(mediaType: .audio)
            let initialEnabled = try #require(initialTracks.first(where: { $0.isEnabled }))
            let targetTrack = try #require(initialTracks.first(where: { !$0.isEnabled }))
            #expect(initialEnabled.trackID != targetTrack.trackID)

            // Hold the main-thread currentItem KVO observer so we deterministically
            // hit the pre-observer window: currentItem === replacementItem while
            // configuredItem and isReadyToPlay still reflect the previous item.
            var heldObserverWork: [(@MainActor () -> Void)] = []
            avPlayer.setItemObserverDispatchForTesting { work in
                heldObserverWork.append(work)
            }
            defer { avPlayer.setItemObserverDispatchForTesting(nil) }

            let replacementItem = AVPlayerItem(url: fixtureURL)
            avPlayer.player.replaceCurrentItem(with: replacementItem)

            #expect(avPlayer.player.currentItem === replacementItem)
            #expect(avPlayer.isReadyToPlay == true)
            #expect(!heldObserverWork.isEmpty)
            // Must NOT return the previous item's stale audio tracks.
            #expect(avPlayer.tracks(mediaType: .audio).isEmpty)
            // Directly attempting to select the stale track must report false.
            #expect(avPlayer.selectTrackIfCurrent(targetTrack) == false)

            // Calling selectAudioTrack during the pre-observer window must keep
            // pendingAudioTrackID instead of dropping it.
            view.selectAudioTrack(trackID: Int(targetTrack.trackID))
            #expect(view.pendingAudioTrackID == Int(targetTrack.trackID))

            // Now let observer(playerItem:) and replacement configuration run.
            avPlayer.setItemObserverDispatchForTesting(nil)
            let queued = heldObserverWork
            heldObserverWork.removeAll()
            for work in queued {
                work()
            }

            try await waitUntil("\(fixtureName): replacement item selects requested audio track") {
                guard avPlayer.player.currentItem === replacementItem,
                      avPlayer.isReadyToPlay else { return false }
                let tracks = avPlayer.tracks(mediaType: .audio)
                return tracks.count == 2 &&
                    tracks.first(where: { $0.trackID == targetTrack.trackID })?.isEnabled == true &&
                    tracks.first(where: { $0.trackID == initialEnabled.trackID })?.isEnabled == false &&
                    view.pendingAudioTrackID == nil
            }
        }
    }

    @Test func avPlayerAutomaticBufferProgressHandlesNonFiniteAndNonPositivePreferredDuration() async throws {
        // Direct helper coverage for non-finite and non-positive preferredForwardBufferDuration
        // when AVPlayerItem.preferredForwardBufferDuration == 0 (automatic).
        for badDuration in [Double.nan, .infinity, -.infinity, 0, -2.5] {
            let progress = KSAVPlayer.bufferingProgressPercent(
                loadedTime: 0.25,
                itemPreferredForwardBufferDuration: 0,
                optionsPreferredForwardBufferDuration: badDuration
            )
            #expect(progress == 50)
        }
        #expect(KSAVPlayer.bufferingProgressPercent(
            loadedTime: 10.0,
            itemPreferredForwardBufferDuration: 0,
            optionsPreferredForwardBufferDuration: .nan
        ) == 100)
        #expect(KSAVPlayer.bufferingProgressPercent(
            loadedTime: .nan,
            itemPreferredForwardBufferDuration: 0,
            optionsPreferredForwardBufferDuration: .nan
        ) == 0)
        #expect(KSAVPlayer.bufferingProgressPercent(
            loadedTime: .infinity,
            itemPreferredForwardBufferDuration: 0,
            optionsPreferredForwardBufferDuration: 1.0
        ) == 0)
        #expect(KSAVPlayer.bufferingProgressPercent(
            loadedTime: .greatestFiniteMagnitude,
            itemPreferredForwardBufferDuration: 0,
            optionsPreferredForwardBufferDuration: 0.5
        ) == 100)

        // End-to-end call into KSAVPlayer.updatePlayableDuration(item:) with a
        // real AVPlayerItem whose preferredForwardBufferDuration == 0.
        let fixtureURL = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures/silent.mp4")
        let options = KSOptions()
        options.avPlayerForwardBufferDuration = 0
        let engine = KSAVPlayer(url: fixtureURL, options: options)
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await waitUntil("KSAVPlayer ready with loadedTimeRanges") {
            engine.isReadyToPlay && !(engine.player.currentItem?.loadedTimeRanges.isEmpty ?? true)
        }
        let item = try #require(engine.player.currentItem)
        #expect(item.preferredForwardBufferDuration == 0)
        for badDuration in [Double.nan, .infinity, -.infinity, 0] {
            options.preferredForwardBufferDuration = badDuration
            engine.updatePlayableDuration(item: item)
            #expect((0 ... 100).contains(engine.bufferingProgress))
        }
    }

    private func waitUntil(
        _ description: String,
        timeout: Duration = .seconds(10),
        condition: @MainActor () -> Bool
    ) async throws {
        struct WaitTimeoutError: Error, CustomStringConvertible {
            let description: String
        }
        let deadline = ContinuousClock.now + timeout
        while !condition() {
            if ContinuousClock.now >= deadline {
                throw WaitTimeoutError(description: "Timed out waiting for: \(description)")
            }
            try await Task.sleep(for: .milliseconds(20))
        }
    }

    private func makeRequest(
        url: String = "/unused.mp4",
        engine: String = "avplayer",
        secondOpen: Bool = false,
        miniBufferSec: Double = 0.8,
        liveStream: Bool = false,
        lowMemoryProfile: Bool = false
    ) -> OpenRequest {
        OpenRequest(
            url: url, engine: engine, userAgent: "", referer: "", preferredDPI: "",
            timeoutSec: 0, forceAVSync: false, hardwareDecode: false, secondOpen: secondOpen,
            miniBufferSec: miniBufferSec, autoDeinterlace: false, deinterlaceDoubleRate: false,
            rtspOverTCP: false, audioDelayMs: 0, qualityEnhance: false, frameInterp: false,
            aspectMode: 0, autoPlay: false, volume: 1, muted: false, rate: 1,
            videoRotateDeg: 0, videoFlipH: false, videoFlipV: false, videoZoom: 1,
            videoBrightness: 0, videoContrast: 0, videoSaturation: 0,
            loopFile: false, abLoopA: -1, abLoopB: -1,
            liveStream: liveStream, lowMemoryProfile: lowMemoryProfile
        )
    }
}

private final class StubAudioTrack: MediaPlayerTrack {
    var trackID: Int32
    var name: String
    var language: String? = "eng"
    var languageCode: String? = "en"
    var mediaType: AVFoundation.AVMediaType = .audio
    var nominalFrameRate: Float = 0
    var bitRate: Int64 = 128_000
    var bitDepth: Int32 = 16
    var isEnabled: Bool
    var isImageSubtitle: Bool = false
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
private final class AudioTrackSpyPlayer: MediaPlayerProtocol {
    weak var delegate: MediaPlayerDelegate?
    var view: UIView?
    var duration: TimeInterval = 0
    var fileSize: Double = 0
    var naturalSize: CGSize = .zero
    var chapters: [Chapter] = []
    var currentPlaybackTime: TimeInterval = 0
    var playableTime: TimeInterval = 0
    var isReadyToPlay: Bool = false
    var playbackState: MediaPlaybackState = .idle
    var loadState: MediaLoadState = .idle
    var isPlaying: Bool = false
    var seekable: Bool = false
    var isMuted: Bool = false
    var allowsExternalPlayback: Bool = false
    var usesExternalPlaybackWhileExternalScreenIsActive: Bool = false
    var isExternalPlaybackActive: Bool = false
    var playbackRate: Float = 1
    var playbackVolume: Float = 1
    var contentMode: UIViewContentMode = .scaleAspectFit
    var subtitleDataSouce: SubtitleDataSouce?
    private let backingPlayer = AVPlayer()
    var playbackCoordinator: AVPlaybackCoordinator { backingPlayer.playbackCoordinator }
    var pipController: KSPictureInPictureController?
    var dynamicInfo: DynamicInfo?

    var stubAudioTracks: [MediaPlayerTrack] = []
    var selectedTrackIDs: [Int32] = []

    required init(url _: URL, options _: KSOptions) {}
    func replace(url _: URL, options _: KSOptions) {}
    func prepareToPlay() {}
    func shutdown() {}
    func seek(time _: TimeInterval, completion: @escaping ((Bool) -> Void)) { completion(true) }
    func play() {}
    func pause() {}
    func enterBackground() {}
    func enterForeground() {}
    func thumbnailImageAtCurrentTime() async -> CGImage? { nil }

    func tracks(mediaType: AVFoundation.AVMediaType) -> [MediaPlayerTrack] {
        mediaType == .audio ? stubAudioTracks : []
    }

    func select(track: some MediaPlayerTrack) {
        selectedTrackIDs.append(track.trackID)
    }
}
