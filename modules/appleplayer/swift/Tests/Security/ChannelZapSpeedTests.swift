import AVFoundation
import CoreMedia
import Foundation
import Libavutil
import Network
import os
import Testing
@testable import KSPlayer

@Suite(.mediaFixture)
struct ChannelZapSpeedTests {
    // MARK: - Opt #2: hlsDiscontinuitySchedule skip predicate

    @Test func hlsDiscontinuityScheduleSkippedOnLiveWithoutDiscontinuityAndKeptOtherwise() {
        // Live HLS with no #EXT-X-DISCONTINUITY seen by FFmpeg skips synchronous URLSession fetch.
        #expect(MEPlayerItem.shouldFetchHLSDiscontinuitySchedule(
            isHLS: true,
            isLiveStream: true,
            hasHLSDiscontinuity: false
        ) == false)

        // Live HLS WITH #EXT-X-DISCONTINUITY still runs full schedule resolution.
        #expect(MEPlayerItem.shouldFetchHLSDiscontinuitySchedule(
            isHLS: true,
            isLiveStream: true,
            hasHLSDiscontinuity: true
        ) == true)

        // Finite VOD HLS always resolves the schedule regardless of log hook.
        #expect(MEPlayerItem.shouldFetchHLSDiscontinuitySchedule(
            isHLS: true,
            isLiveStream: false,
            hasHLSDiscontinuity: false
        ) == true)
        #expect(MEPlayerItem.shouldFetchHLSDiscontinuitySchedule(
            isHLS: true,
            isLiveStream: false,
            hasHLSDiscontinuity: true
        ) == true)

        // Non-HLS containers never fetch HLS discontinuity schedules.
        #expect(MEPlayerItem.shouldFetchHLSDiscontinuitySchedule(
            isHLS: false,
            isLiveStream: false,
            hasHLSDiscontinuity: true
        ) == false)
    }

    // MARK: - Opt #3: Audio-nonblocking initial playable() & 0.15s two-stage threshold

    @Test func audioZeroFramesDoesNotBlockInitialOpenButStillGatesRebuffer() {
        let options = KSOptions()
        options.isLiveStream = true
        options.isSecondOpen = true
        options.preferredForwardBufferDuration = 3.0

        // CapacityProtocol.loadedTime == (packetCount + frameCount) / fps.
        // With fps == 100: (16 + 4) / 100 = 0.20s.
        let videoReady = StubCapacity(
            mediaType: .video,
            fps: 100,
            packetCount: 16,
            frameCount: 4,
            isEndOfFile: false
        )
        let audioLagging = StubCapacity(
            mediaType: .audio,
            fps: 100,
            packetCount: 0,
            frameCount: 0,
            isEndOfFile: false
        )

        // Initial open (isFirst == true): lagging audio must NOT block video frame 1.
        let initial = options.playable(capacitys: [videoReady, audioLagging], isFirst: true, isSeek: false)
        #expect(initial.isPlayable == true)

        // Mid-stream rebuffer (isFirst == false): audio with frameCount == 0 still gates playability.
        let videoBufferedForRebuffer = StubCapacity(
            mediaType: .video,
            fps: 100,
            packetCount: 120,
            frameCount: 30,
            isEndOfFile: false
        )
        let rebuffer = options.playable(
            capacitys: [videoBufferedForRebuffer, audioLagging],
            isFirst: false,
            isSeek: false
        )
        #expect(rebuffer.isPlayable == false)
    }

    @Test func audioOnlyLiveStreamRequiresDecodedFramesForPlayable() {
        for secondOpen in [false, true] {
            let options = KSOptions()
            options.isLiveStream = true
            options.isSecondOpen = secondOpen
            options.preferredForwardBufferDuration = 3.0

            let zeroFrames = StubCapacity(
                mediaType: .audio,
                fps: 100,
                packetCount: 0,
                frameCount: 0,
                isEndOfFile: false
            )
            let zeroState = options.playable(capacitys: [zeroFrames], isFirst: true, isSeek: false)
            #expect(zeroState.isPlayable == false)
            #expect(zeroState.isStarved == true)

            let oneFrame = StubCapacity(
                mediaType: .audio,
                fps: 100,
                packetCount: 200,
                frameCount: 1,
                isEndOfFile: false
            )
            let oneState = options.playable(capacitys: [oneFrame], isFirst: true, isSeek: false)
            #expect(oneState.isPlayable == false)

            let bufferedAudio = StubCapacity(
                mediaType: .audio,
                fps: 100,
                packetCount: 150,
                frameCount: 4,
                isEndOfFile: false
            ) // 1.54s >= 3.0 / 2
            let readyState = options.playable(capacitys: [bufferedAudio], isFirst: true, isSeek: false)
            #expect(readyState.isPlayable == true)
            #expect(readyState.isStarved == false)
        }
    }

    @Test func cleanLiveMasterHLSUsesZeroExtraStartupRequestsAndReanchorsLaterDiscontinuity() async throws {
        let fixturesDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures")
        let seg0 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-reset-av-first.ts"))
        let seg1 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-forward-av-second.ts"))

        let masterPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-STREAM-INF:BANDWIDTH=800000
        variant.m3u8

        """
        let initialVariant = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        #EXTINF:7.064,
        seg0.ts

        """
        let updatedVariant = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        #EXTINF:7.064,
        seg0.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7.064,
        seg1.ts
        #EXT-X-ENDLIST

        """

        let state = OSAllocatedUnfairLock(initialState: (
            variantRequests: 0,
            appendDiscontinuity: false,
            servedSeg1: false
        ))
        let server = try ZapHTTPFixture { path in
            switch path {
            case "/master.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(masterPlaylist.utf8))
            case "/variant.m3u8":
                let body = state.withLock { s -> String in
                    s.variantRequests += 1
                    return s.appendDiscontinuity ? updatedVariant : initialVariant
                }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(body.utf8))
            case "/seg0.ts":
                return .init(status: 200, type: "video/mp2t", body: seg0)
            case "/seg1.ts":
                state.withLock { $0.servedSeg1 = true }
                return .init(status: 200, type: "video/mp2t", body: seg1)
            default:
                return .init(status: 404, type: "text/plain", body: Data())
            }
        }
        defer { server.stop() }
        let masterURL = try await server.url("/master.m3u8")

        let options = KSOptions()
        options.hardwareDecode = false
        options.isLiveStream = true
        options.isSecondOpen = true
        options.maxAnalyzeDuration = 600_000
        let item = MEPlayerItem(url: masterURL, options: options)
        let probe = ZapSourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }

        item.prepareToPlay()
        try await eventually("clean live master HLS open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(probe.error == nil)

        // Clean live startup must make zero extra variant playlist requests beyond FFmpeg's single fetch.
        let startupVariantRequests = state.withLock { $0.variantRequests }
        #expect(startupVariantRequests == 1)

        // Append a forward-jumping #EXT-X-DISCONTINUITY segment after startup and let playback drain it.
        state.withLock { $0.appendDiscontinuity = true }
        probe.releaseOpen()

        var maxPresentationSeconds = 0.0
        var maxPlaybackTime = 0.0
        var sawNonZeroOffset = false
        var frameCount = 0
        try await eventually("live HLS crosses appended discontinuity") {
            while let video = item.getVideoOutputRender(force: true) {
                let sec = video.presentationTime.seconds
                if sec.isFinite {
                    maxPresentationSeconds = max(maxPresentationSeconds, sec)
                    frameCount += 1
                }
                if video.presentationOffset != .zero {
                    sawNonZeroOffset = true
                }
                maxPlaybackTime = max(maxPlaybackTime, item.currentPlaybackTime)
            }
            while item.getAudioOutputRender() != nil {}
            return probe.isFinished || probe.error != nil
        }

        #expect(probe.error == nil)
        #expect(state.withLock { $0.servedSeg1 } == true)
        #expect(frameCount > 0)
        #expect(sawNonZeroOffset == true)
        // seg0 (1.536..8.600) + seg1 (7.064s anchored at 1.536 + 7.064 = 8.600..15.664):
        // must cross into seg1 (> 10s) and stay anchored inside the 14s window (< 16.5s, never 20s+).
        #expect(maxPresentationSeconds > 10.0)
        #expect(maxPresentationSeconds < 16.5)
        #expect(maxPlaybackTime < 15.5)
    }

    @Test func cleanLiveMasterHLSWithLargeUnbufferedVariantStillReanchorsLaterDiscontinuity() async throws {
        let fixturesDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures")
        let seg0 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-reset-av-first.ts"))
        let seg1 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-forward-av-second.ts"))

        // Exceed FFmpeg's 32 KiB AVIO buffer so startup leaves hlsSchedule == nil
        // while preserving hlsScheduleURL and hlsScheduleIsComplete == false.
        let padding = String(repeating: "# pad-comment-line-for-large-variant-playlist\n", count: 900)
        let masterPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-STREAM-INF:BANDWIDTH=800000
        variant.m3u8

        """
        let initialVariant = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        \(padding)#EXTINF:7.064,
        seg0.ts

        """
        let updatedVariant = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        \(padding)#EXTINF:7.064,
        seg0.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7.064,
        seg1.ts
        #EXT-X-ENDLIST

        """

        let state = OSAllocatedUnfairLock(initialState: (
            variantRequests: 0,
            appendDiscontinuity: false,
            servedSeg1: false
        ))
        let server = try ZapHTTPFixture { path in
            switch path {
            case "/master.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(masterPlaylist.utf8))
            case "/variant.m3u8":
                let body = state.withLock { s -> String in
                    s.variantRequests += 1
                    return s.appendDiscontinuity ? updatedVariant : initialVariant
                }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(body.utf8))
            case "/seg0.ts":
                return .init(status: 200, type: "video/mp2t", body: seg0)
            case "/seg1.ts":
                state.withLock { $0.servedSeg1 = true }
                return .init(status: 200, type: "video/mp2t", body: seg1)
            default:
                return .init(status: 404, type: "text/plain", body: Data())
            }
        }
        defer { server.stop() }
        let masterURL = try await server.url("/master.m3u8")

        let options = KSOptions()
        options.hardwareDecode = false
        options.isLiveStream = true
        options.isSecondOpen = true
        options.maxAnalyzeDuration = 600_000
        let item = MEPlayerItem(url: masterURL, options: options)
        let probe = ZapSourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }

        item.prepareToPlay()
        try await eventually("large live master HLS open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(probe.error == nil)
        #expect(state.withLock { $0.variantRequests } == 1)

        state.withLock { $0.appendDiscontinuity = true }
        probe.releaseOpen()

        var maxPresentationSeconds = 0.0
        var sawNonZeroOffset = false
        try await eventually("large live HLS crosses appended discontinuity") {
            while let video = item.getVideoOutputRender(force: true) {
                let sec = video.presentationTime.seconds
                if sec.isFinite {
                    maxPresentationSeconds = max(maxPresentationSeconds, sec)
                }
                if video.presentationOffset != .zero {
                    sawNonZeroOffset = true
                }
            }
            while item.getAudioOutputRender() != nil {}
            return probe.isFinished || probe.error != nil
        }

        #expect(probe.error == nil)
        #expect(state.withLock { $0.servedSeg1 } == true)
        #expect(sawNonZeroOffset == true)
        #expect(maxPresentationSeconds > 10.0)
        #expect(maxPresentationSeconds < 16.5)
    }


    @Test func cleanLiveKeepAliveMultiVariantMasterHLSReanchorsLaterDiscontinuity() async throws {
        let fixturesDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures")
        let seg0 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-reset-av-first.ts"))
        let seg1 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-forward-av-second.ts"))

        let masterPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-STREAM-INF:BANDWIDTH=800000
        variant0.m3u8
        #EXT-X-STREAM-INF:BANDWIDTH=400000
        variant1.m3u8

        """
        let initialVariant0 = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        #EXTINF:7.064,
        seg0.ts

        """
        let updatedVariant0 = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        #EXTINF:7.064,
        seg0.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7.064,
        seg1.ts
        #EXT-X-ENDLIST

        """
        // Sibling variant with deliberately different EXTINF duration to verify
        // keep-alive AVIOContext reuse never attributes variant1's buffer to variant0.
        let siblingVariant1 = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:3
        #EXT-X-MEDIA-SEQUENCE:0
        #EXTINF:2.000,
        seg0.ts

        """

        let state = OSAllocatedUnfairLock(initialState: (
            variant0Requests: 0,
            appendDiscontinuity: false,
            servedSeg1: false
        ))
        let server = try ZapHTTPFixture(keepAlive: true) { path in
            switch path {
            case "/master.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(masterPlaylist.utf8))
            case "/variant0.m3u8":
                let body = state.withLock { s -> String in
                    s.variant0Requests += 1
                    return s.appendDiscontinuity ? updatedVariant0 : initialVariant0
                }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(body.utf8))
            case "/variant1.m3u8":
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(siblingVariant1.utf8))
            case "/seg0.ts":
                return .init(status: 200, type: "video/mp2t", body: seg0)
            case "/seg1.ts":
                state.withLock { $0.servedSeg1 = true }
                return .init(status: 200, type: "video/mp2t", body: seg1)
            default:
                return .init(status: 404, type: "text/plain", body: Data())
            }
        }
        defer { server.stop() }
        let masterURL = try await server.url("/master.m3u8")

        let options = KSOptions()
        options.hardwareDecode = false
        options.isLiveStream = true
        options.isSecondOpen = true
        options.maxAnalyzeDuration = 600_000
        let item = MEPlayerItem(url: masterURL, options: options)
        let probe = ZapSourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }

        item.prepareToPlay()
        try await eventually("keep-alive multi-variant live master HLS open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(probe.error == nil)
        // Clean live startup must make zero extra variant0 fetches beyond FFmpeg's single fetch.
        #expect(state.withLock { $0.variant0Requests } == 1)

        state.withLock { $0.appendDiscontinuity = true }
        probe.releaseOpen()

        var maxPresentationSeconds = 0.0
        var sawNonZeroOffset = false
        try await eventually("keep-alive live HLS crosses appended discontinuity") {
            while let video = item.getVideoOutputRender(force: true) {
                let sec = video.presentationTime.seconds
                if sec.isFinite {
                    maxPresentationSeconds = max(maxPresentationSeconds, sec)
                }
                if video.presentationOffset != .zero {
                    sawNonZeroOffset = true
                }
            }
            while item.getAudioOutputRender() != nil {}
            return probe.isFinished || probe.error != nil
        }

        #expect(probe.error == nil)
        #expect(state.withLock { $0.servedSeg1 } == true)
        #expect(sawNonZeroOffset == true)
        #expect(maxPresentationSeconds > 10.0)
        #expect(maxPresentationSeconds < 16.5)
    }

    @Test(arguments: [false, true])
    func cleanLiveDisjointSlidingHLSWindowReanchorsLeadingDiscontinuity(useMaster: Bool) async throws {
        let fixturesDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures")
        let seg0 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-reset-av-first.ts"))
        let seg1 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-forward-av-second.ts"))

        let masterPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-STREAM-INF:BANDWIDTH=800000
        live.m3u8

        """
        let initialPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        #EXTINF:7.064,
        seg0.ts

        """
        // Window slides completely past seg0 (seq 0 -> seq 1) with leading #EXT-X-DISCONTINUITY.
        let slidPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:1
        #EXT-X-DISCONTINUITY
        #EXTINF:7.064,
        seg1.ts
        #EXT-X-ENDLIST

        """

        let state = OSAllocatedUnfairLock(initialState: (
            masterRequests: 0,
            mediaRequests: 0,
            slid: false,
            servedSeg1: false
        ))
        let server = try ZapHTTPFixture { path in
            switch path {
            case "/master.m3u8":
                state.withLock { $0.masterRequests += 1 }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(masterPlaylist.utf8))
            case "/live.m3u8":
                let body = state.withLock { s -> String in
                    s.mediaRequests += 1
                    return s.slid ? slidPlaylist : initialPlaylist
                }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(body.utf8))
            case "/seg0.ts":
                return .init(status: 200, type: "video/mp2t", body: seg0)
            case "/seg1.ts":
                state.withLock { $0.servedSeg1 = true }
                return .init(status: 200, type: "video/mp2t", body: seg1)
            default:
                return .init(status: 404, type: "text/plain", body: Data())
            }
        }
        defer { server.stop() }
        let rootURL = try await server.url(useMaster ? "/master.m3u8" : "/live.m3u8")

        let options = KSOptions()
        options.hardwareDecode = false
        options.isLiveStream = true
        options.isSecondOpen = true
        options.maxAnalyzeDuration = 600_000
        let item = MEPlayerItem(url: rootURL, options: options)
        let probe = ZapSourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }

        item.prepareToPlay()
        try await eventually("disjoint sliding HLS open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(probe.error == nil)
        #expect(state.withLock { $0.mediaRequests } == 1)
        if useMaster {
            #expect(state.withLock { $0.masterRequests } == 1)
        }

        state.withLock { $0.slid = true }
        probe.releaseOpen()

        var maxPresentationSeconds = 0.0
        var maxPlaybackTime = 0.0
        var sawNonZeroOffset = false
        try await eventually("disjoint sliding HLS crosses leading discontinuity") {
            while let video = item.getVideoOutputRender(force: true) {
                let sec = video.presentationTime.seconds
                if sec.isFinite {
                    maxPresentationSeconds = max(maxPresentationSeconds, sec)
                }
                if video.presentationOffset != .zero {
                    sawNonZeroOffset = true
                }
                maxPlaybackTime = max(maxPlaybackTime, item.currentPlaybackTime)
            }
            while item.getAudioOutputRender() != nil {}
            return probe.isFinished || probe.error != nil
        }

        #expect(probe.error == nil)
        #expect(state.withLock { $0.servedSeg1 } == true)
        #expect(sawNonZeroOffset == true)
        #expect(maxPresentationSeconds > 10.0)
        #expect(maxPresentationSeconds < 16.5)
        #expect(maxPlaybackTime < 15.0)
    }

    @Test func successiveDisjointSlidingHLSWindowsKeepPriorDiscontinuityOffset() async throws {
        let fixturesDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures")
        let seg0 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-reset-av-first.ts"))
        let seg1 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-forward-av-second.ts"))

        let playlistSeq0 = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        #EXTINF:7.064,
        seg0.ts

        """
        let playlistSeq1 = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:1
        #EXT-X-DISCONTINUITY
        #EXTINF:7.064,
        seg1.ts

        """
        // Second disjoint slide skips seq 2 (0 -> 1 -> 3) with another leading discontinuity.
        let playlistSeq3 = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:3
        #EXT-X-DISCONTINUITY
        #EXTINF:7.064,
        seg3.ts
        #EXT-X-ENDLIST

        """

        let state = OSAllocatedUnfairLock(initialState: (
            stage: 0,
            servedSeg1: false,
            servedSeg3: false
        ))
        let server = try ZapHTTPFixture { path in
            switch path {
            case "/live.m3u8":
                let body = state.withLock { s -> String in
                    switch s.stage {
                    case 0: return playlistSeq0
                    case 1: return playlistSeq1
                    default: return playlistSeq3
                    }
                }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(body.utf8))
            case "/seg0.ts":
                return .init(status: 200, type: "video/mp2t", body: seg0)
            case "/seg1.ts":
                state.withLock { s in
                    s.servedSeg1 = true
                    s.stage = 2
                }
                return .init(status: 200, type: "video/mp2t", body: seg1)
            case "/seg3.ts":
                state.withLock { $0.servedSeg3 = true }
                return .init(status: 200, type: "video/mp2t", body: seg1)
            default:
                return .init(status: 404, type: "text/plain", body: Data())
            }
        }
        defer { server.stop() }
        let mediaURL = try await server.url("/live.m3u8")

        let options = KSOptions()
        options.hardwareDecode = false
        options.isLiveStream = true
        options.isSecondOpen = true
        options.maxAnalyzeDuration = 600_000
        let item = MEPlayerItem(url: mediaURL, options: options)
        let probe = ZapSourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }

        item.prepareToPlay()
        try await eventually("successive disjoint HLS open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(probe.error == nil)

        state.withLock { $0.stage = 1 }
        probe.releaseOpen()

        var firstPresentationSeconds: Double?
        var maxPresentationSeconds = 0.0
        var sawNonZeroOffset = false
        try await eventually("successive disjoint HLS 0 -> 1 -> 3 completes") {
            while let video = item.getVideoOutputRender(force: true) {
                let sec = video.presentationTime.seconds
                if sec.isFinite {
                    if firstPresentationSeconds == nil {
                        firstPresentationSeconds = sec
                    }
                    maxPresentationSeconds = max(maxPresentationSeconds, sec)
                }
                if video.presentationOffset != .zero {
                    sawNonZeroOffset = true
                }
            }
            while item.getAudioOutputRender() != nil {}
            return probe.isFinished || probe.error != nil
        }

        let startSec = try #require(firstPresentationSeconds)
        let span = maxPresentationSeconds - startSec
        #expect(probe.error == nil)
        #expect(state.withLock { $0.servedSeg1 && $0.servedSeg3 } == true)
        #expect(sawNonZeroOffset == true)
        // Three 7.064s segments span ~21.09s (never unadjusted ~32.43s).
        #expect(span > 20.0)
        #expect(span < 22.0)
    }

    @Test func unbufferedDirectSlidingHLSWindowReanchorsShortForwardJump() async throws {
        let fixturesDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures")
        let seg0 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-reset-av-first.ts"))
        let seg1 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-short-jump-av-second.ts"))

        let padding = String(repeating: "# pad-comment-line-for-44kib-sliding-live-playlist\n", count: 900)
        let initialPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        \(padding)#EXTINF:7.064,
        seg0.ts

        """
        let slidPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:1
        \(padding)#EXT-X-DISCONTINUITY
        #EXTINF:7.064,
        seg1.ts
        #EXT-X-ENDLIST

        """

        let state = OSAllocatedUnfairLock(initialState: (
            mediaRequests: 0,
            slid: false,
            servedSeg1: false
        ))
        let server = try ZapHTTPFixture { path in
            switch path {
            case "/live.m3u8":
                let body = state.withLock { s -> String in
                    s.mediaRequests += 1
                    return s.slid ? slidPlaylist : initialPlaylist
                }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(body.utf8))
            case "/seg0.ts":
                return .init(status: 200, type: "video/mp2t", body: seg0)
            case "/seg1.ts":
                state.withLock { $0.servedSeg1 = true }
                return .init(status: 200, type: "video/mp2t", body: seg1)
            default:
                return .init(status: 404, type: "text/plain", body: Data())
            }
        }
        defer { server.stop() }
        let mediaURL = try await server.url("/live.m3u8")

        let options = KSOptions()
        options.hardwareDecode = false
        options.isLiveStream = true
        options.isSecondOpen = true
        options.maxAnalyzeDuration = 600_000
        let item = MEPlayerItem(url: mediaURL, options: options)
        let probe = ZapSourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }

        item.prepareToPlay()
        try await eventually("unbuffered direct sliding HLS open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(probe.error == nil)
        #expect(state.withLock { $0.mediaRequests } == 1)

        state.withLock { $0.slid = true }
        probe.releaseOpen()

        var firstPresentationSeconds: Double?
        var maxPresentationSeconds = 0.0
        var sawNonZeroOffset = false
        try await eventually("unbuffered direct sliding HLS crosses short forward jump") {
            while let video = item.getVideoOutputRender(force: true) {
                let sec = video.presentationTime.seconds
                if sec.isFinite {
                    if firstPresentationSeconds == nil {
                        firstPresentationSeconds = sec
                    }
                    maxPresentationSeconds = max(maxPresentationSeconds, sec)
                }
                if video.presentationOffset != .zero {
                    sawNonZeroOffset = true
                }
            }
            while item.getAudioOutputRender() != nil {}
            return probe.isFinished || probe.error != nil
        }

        let startSec = try #require(firstPresentationSeconds)
        let span = maxPresentationSeconds - startSec
        #expect(probe.error == nil)
        #expect(state.withLock { $0.servedSeg1 } == true)
        #expect(sawNonZeroOffset == true)
        // Re-anchored short forward jump spans ~14.03s (not unanchored ~14.63s).
        #expect(span > 13.5)
        #expect(span < 14.3)
    }

    @Test func largeDirectCustomIOPlaylistPreservesRefreshURLForLaterDiscontinuity() async throws {
        let fixturesDir = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Fixtures")
        let seg0 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-reset-av-first.ts"))
        let seg1 = try Data(contentsOf: fixturesDir.appendingPathComponent("pts-forward-av-second.ts"))

        let padding = String(repeating: "# pad-comment-line-for-44kib-custom-io-direct-playlist\n", count: 900)
        let initialPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        \(padding)#EXTINF:7.064,
        seg0.ts

        """
        let updatedPlaylist = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-TARGETDURATION:8
        #EXT-X-MEDIA-SEQUENCE:0
        \(padding)#EXTINF:7.064,
        seg0.ts
        #EXT-X-DISCONTINUITY
        #EXTINF:7.064,
        seg1.ts
        #EXT-X-ENDLIST

        """

        let state = OSAllocatedUnfairLock(initialState: (
            mediaRequests: 0,
            servedSeg1: false
        ))
        let server = try ZapHTTPFixture { path in
            switch path {
            case "/live.m3u8":
                state.withLock { $0.mediaRequests += 1 }
                return .init(status: 200, type: "application/vnd.apple.mpegurl", body: Data(updatedPlaylist.utf8))
            case "/seg0.ts":
                return .init(status: 200, type: "video/mp2t", body: seg0)
            case "/seg1.ts":
                state.withLock { $0.servedSeg1 = true }
                return .init(status: 200, type: "video/mp2t", body: seg1)
            default:
                return .init(status: 404, type: "text/plain", body: Data())
            }
        }
        defer { server.stop() }
        let mediaURL = try await server.url("/live.m3u8")

        let options = ZapCustomIOOptions(bytes: Data(initialPlaylist.utf8))
        options.hardwareDecode = false
        options.isLiveStream = true
        options.isSecondOpen = true
        options.maxAnalyzeDuration = 600_000
        let item = MEPlayerItem(url: mediaURL, options: options)
        let probe = ZapSourceProbe(holdOpen: true)
        item.delegate = probe
        defer {
            item.shutdown()
            probe.releaseOpen()
        }

        item.prepareToPlay()
        try await eventually("large custom-IO direct HLS open") { probe.isOpen || probe.error != nil }
        try #require(probe.isOpen)
        #expect(probe.error == nil)
        // Custom-IO initial playlist must make zero startup HTTP fetches to /live.m3u8.
        #expect(state.withLock { $0.mediaRequests } == 0)

        probe.releaseOpen()

        var maxPresentationSeconds = 0.0
        var maxPlaybackTime = 0.0
        var sawNonZeroOffset = false
        try await eventually("large custom-IO direct HLS crosses appended discontinuity") {
            while let video = item.getVideoOutputRender(force: true) {
                let sec = video.presentationTime.seconds
                if sec.isFinite {
                    maxPresentationSeconds = max(maxPresentationSeconds, sec)
                }
                if video.presentationOffset != .zero {
                    sawNonZeroOffset = true
                }
                maxPlaybackTime = max(maxPlaybackTime, item.currentPlaybackTime)
            }
            while item.getAudioOutputRender() != nil {}
            return probe.isFinished || probe.error != nil
        }

        #expect(probe.error == nil)
        #expect(state.withLock { $0.servedSeg1 } == true)
        #expect(sawNonZeroOffset == true)
        #expect(maxPresentationSeconds > 10.0)
        #expect(maxPresentationSeconds < 16.5)
        #expect(maxPlaybackTime < 15.0)
    }

    @Test func liveSecondOpenUsesFastInitialThresholdAndSteadyStateRebufferThreshold() {
        let options = KSOptions()
        options.isLiveStream = true
        options.isSecondOpen = true
        options.preferredForwardBufferDuration = 3.0

        // CapacityProtocol.loadedTime == (packetCount + frameCount) / fps.
        // Using fps == 100 makes loadedTime exact in 0.01s increments.
        let belowInitial = StubCapacity(
            mediaType: .video,
            fps: 100,
            packetCount: 10,
            frameCount: 4,
            isEndOfFile: false
        ) // 0.14s
        let atInitial = StubCapacity(
            mediaType: .video,
            fps: 100,
            packetCount: 11,
            frameCount: 4,
            isEndOfFile: false
        ) // 0.15s
        let midRebuffer = StubCapacity(
            mediaType: .video,
            fps: 100,
            packetCount: 55,
            frameCount: 10,
            isEndOfFile: false
        ) // 0.65s
        let atRebuffer = StubCapacity(
            mediaType: .video,
            fps: 100,
            packetCount: 80,
            frameCount: 20,
            isEndOfFile: false
        ) // 1.00s

        #expect(options.playable(capacitys: [belowInitial], isFirst: true, isSeek: false).isPlayable == false)
        #expect(options.playable(capacitys: [atInitial], isFirst: true, isSeek: false).isPlayable == true)

        // Mid-stream underrun rebuffer (!isFirst) keeps the 1.0s steady-state threshold.
        #expect(options.playable(capacitys: [atInitial], isFirst: false, isSeek: false).isPlayable == false)
        #expect(options.playable(capacitys: [midRebuffer], isFirst: false, isSeek: false).isPlayable == false)
        #expect(options.playable(capacitys: [atRebuffer], isFirst: false, isSeek: false).isPlayable == true)
    }

    @MainActor
    @Test func liveStreamRendersFirstFrameImmediatelyOnInitialLoadingState() {
        let options = KSOptions()
        options.isLiveStream = true
        options.isSecondOpen = true
        let url = URL(fileURLWithPath: "/unused-live-first-frame.ts")
        let player = KSMEPlayer(url: url, options: options)
        defer { player.shutdown() }

        let spyOutput = SpyVideoOutput(options: options)
        player.setVideoOutputForTesting(spyOutput)

        let initialBuffering = LoadingState(
            loadedTime: 0.04,
            progress: 25,
            packetCount: 2,
            frameCount: 1,
            isEndOfFile: false,
            isPlayable: false,
            isFirst: true,
            isSeek: false,
            isStarved: false
        )
        player.applyLoadingStateForTesting(initialBuffering)
        #expect(spyOutput.readNextFrameCount == 1)
    }

    // MARK: - Opt #4: Fast-probe automatic safe fallback retry predicate

    @Test func fastProbeRetryPredicateTriggersOnceOnIncompleteStreamsAndNeverLoops() {
        let completeVideo = MEPlayerItem.ProbedStreamSummary(
            isVideo: true,
            isAudio: false,
            width: 1920,
            height: 1080,
            pixelFormat: AV_PIX_FMT_YUV420P.rawValue
        )
        let missingDimensionsVideo = MEPlayerItem.ProbedStreamSummary(
            isVideo: true,
            isAudio: false,
            width: 0,
            height: 1080,
            pixelFormat: AV_PIX_FMT_YUV420P.rawValue
        )
        let missingPixFmtVideo = MEPlayerItem.ProbedStreamSummary(
            isVideo: true,
            isAudio: false,
            width: 1920,
            height: 1080,
            pixelFormat: AV_PIX_FMT_NONE.rawValue
        )
        let audioOnly = MEPlayerItem.ProbedStreamSummary(
            isVideo: false,
            isAudio: true
        )
        let attachedPic = MEPlayerItem.ProbedStreamSummary(
            isVideo: true,
            isAudio: false,
            isAttachedPic: true,
            width: 0,
            height: 0,
            pixelFormat: AV_PIX_FMT_NONE.rawValue
        )

        // Complete streams do not retry.
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: false,
            findStreamInfoResult: 0,
            streams: [completeVideo, audioOnly]
        ) == false)
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: false,
            findStreamInfoResult: 0,
            streams: [audioOnly, attachedPic]
        ) == false)

        // Zero usable streams or incomplete video parameters trigger fallback retry.
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: false,
            findStreamInfoResult: 0,
            streams: []
        ) == true)
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: false,
            findStreamInfoResult: 0,
            streams: [attachedPic]
        ) == true)
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: false,
            findStreamInfoResult: 0,
            streams: [missingDimensionsVideo, audioOnly]
        ) == true)
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: false,
            findStreamInfoResult: 0,
            streams: [missingPixFmtVideo, audioOnly]
        ) == true)
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: false,
            findStreamInfoResult: -1,
            streams: []
        ) == true)

        // At most 1 retry: once alreadyRetried == true, never retry again.
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: true,
            findStreamInfoResult: 0,
            streams: [missingPixFmtVideo]
        ) == false)
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 1_000_000,
            alreadyRetried: true,
            findStreamInfoResult: -1,
            streams: []
        ) == false)

        // Full fallback budget or unset probesize does not trigger fast-probe retry.
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: 16_000_000,
            alreadyRetried: false,
            findStreamInfoResult: 0,
            streams: [missingPixFmtVideo]
        ) == false)
        #expect(MEPlayerItem.shouldRetryFastProbe(
            probesize: nil,
            alreadyRetried: false,
            findStreamInfoResult: 0,
            streams: [missingPixFmtVideo]
        ) == false)
    }
}

private struct StubCapacity: CapacityProtocol {
    var fps: Float
    var packetCount: Int
    var frameCount: Int
    var frameMaxCount: Int = 16
    var isEndOfFile: Bool
    var mediaType: AVFoundation.AVMediaType

    init(
        mediaType: AVFoundation.AVMediaType,
        fps: Float = 100,
        packetCount: Int,
        frameCount: Int,
        isEndOfFile: Bool
    ) {
        self.mediaType = mediaType
        self.fps = fps
        self.packetCount = packetCount
        self.frameCount = frameCount
        self.isEndOfFile = isEndOfFile
    }
}

private final class SpyVideoOutput: UIView, VideoOutput {
    weak var renderSource: OutputRenderSourceDelegate?
    weak var displayLayerDelegate: DisplayLayerDelegate?
    var options: KSOptions
    let displayLayer = AVSampleBufferDisplayLayer()
    var pixelBuffer: PixelBufferProtocol?
    var readNextFrameCount = 0

    required init(options: KSOptions) {
        self.options = options
        super.init(frame: .zero)
    }

    @available(*, unavailable)
    required init?(coder _: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    func pause() {}
    func flush() {}
    func play() {}
    func invalidate() {}
    func readNextFrame() {
        readNextFrameCount += 1
    }
}

private final class ZapSourceProbe: MEPlayerDelegate {
    private let lock = NSLock()
    private var opened = false
    private var finished = false
    private var failure: NSError?
    private let openGate: DispatchSemaphore?

    var isOpen: Bool { lock.withLock { opened } }
    var isFinished: Bool { lock.withLock { finished } }
    var error: NSError? { lock.withLock { failure } }

    init(holdOpen: Bool = false) {
        openGate = holdOpen ? DispatchSemaphore(value: 0) : nil
    }

    func releaseOpen() {
        openGate?.signal()
    }

    func sourceDidChange(_: MEPlayerItem, loadingState _: LoadingState) {}
    func sourceDidOpened(_: MEPlayerItem) {
        lock.withLock { opened = true }
        _ = openGate?.wait(timeout: .now() + 30)
    }
    func sourceDidFailed(_: MEPlayerItem, error: NSError) {
        lock.withLock { failure = error }
    }
    func sourceDidFinished(_: MEPlayerItem) {
        lock.withLock { finished = true }
    }
    func sourceDidChange(oldBitRate _: Int64, newBitrate _: Int64) {}
    @MainActor func hasPendingVideoFrame(for _: MEPlayerItem) -> Bool { false }
}

private final class ZapMemoryInput: AbstractAVIOContext {
    private let bytes: Data
    private var position = 0

    init(bytes: Data) {
        self.bytes = bytes
        super.init(bufferSize: 4096)
    }

    override func read(buffer: UnsafePointer<UInt8>?, size: Int32) -> Int32 {
        let count = min(Int(size), bytes.count - position)
        guard let buffer, count > 0 else { return AVError.eof.code }
        bytes.withUnsafeBytes { raw in
            UnsafeMutableRawPointer(mutating: buffer).copyMemory(from: raw.baseAddress! + position, byteCount: count)
        }
        position += count
        return Int32(count)
    }

    override func seek(offset: Int64, whence: Int32) -> Int64 {
        let target = offset + (whence == SEEK_CUR ? Int64(position) : whence == SEEK_END ? Int64(bytes.count) : 0)
        guard target >= 0, target <= bytes.count else { return -1 }
        position = Int(target)
        return target
    }

    override func fileSize() -> Int64 { Int64(bytes.count) }
}

private final class ZapCustomIOOptions: KSOptions {
    private let bytes: Data

    init(bytes: Data) {
        self.bytes = bytes
        super.init()
    }

    override func process(url _: URL) -> AbstractAVIOContext? {
        ZapMemoryInput(bytes: bytes)
    }
}

private final class ZapHTTPFixture {
    struct Response {
        let status: Int
        var type = "text/plain"
        var body = Data()
    }

    private let queue = DispatchQueue(label: "ZapHTTPFixture")
    private let listener: NWListener
    private let keepAlive: Bool
    private let respond: (String) -> Response

    init(keepAlive: Bool = false, respond: @escaping (String) -> Response) throws {
        self.keepAlive = keepAlive
        self.respond = respond
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        listener = try NWListener(using: parameters)
        listener.newConnectionHandler = { [weak self] connection in
            guard let self else { connection.cancel(); return }
            connection.start(queue: self.queue)
            self.receive(connection, buffered: Data())
        }
        listener.start(queue: queue)
    }

    deinit { listener.cancel() }
    func stop() { listener.cancel() }

    @MainActor
    func url(_ path: String) async throws -> URL {
        try await eventually("ZapHTTPFixture port") { (listener.port?.rawValue ?? 0) > 0 }
        let port = try #require(listener.port)
        return try #require(URL(string: "http://127.0.0.1:\(port.rawValue)\(path)"))
    }

    private func receive(_ connection: NWConnection, buffered: Data) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 8192) { [weak self] data, _, done, error in
            guard let self, let data, error == nil else { connection.cancel(); return }
            let request = buffered + data
            let rawHead = String(decoding: request, as: UTF8.self)
            guard rawHead.contains("\r\n\r\n") else {
                if done || request.count > 16384 {
                    connection.cancel()
                } else {
                    self.receive(connection, buffered: request)
                }
                return
            }
            let lines = rawHead.components(separatedBy: "\r\n")
            let startLine = lines[0].split(separator: " ")
            guard startLine.count >= 2 else { connection.cancel(); return }
            let response = self.respond(String(startLine[1]))
            let connHeader = self.keepAlive ? "keep-alive" : "close"
            let head = "HTTP/1.1 \(response.status) OK\r\nContent-Type: \(response.type)\r\nContent-Length: \(response.body.count)\r\nConnection: \(connHeader)\r\n\r\n"
            var wire = Data(head.utf8)
            wire.append(response.body)
            let remainder: Data = {
                if let range = rawHead.range(of: "\r\n\r\n") {
                    let consumed = rawHead[..<range.upperBound].utf8.count
                    if consumed < request.count {
                        return request.subdata(in: consumed ..< request.count)
                    }
                }
                return Data()
            }()
            connection.send(content: wire, completion: .contentProcessed { [weak self] sendErr in
                guard let self, self.keepAlive, sendErr == nil else {
                    connection.cancel()
                    return
                }
                self.receive(connection, buffered: remainder)
            })
        }
    }
}
