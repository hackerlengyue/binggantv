import AVFoundation
import Network
import Testing
@testable import KSPlayer

@MainActor
@Suite(.mediaFixture)
struct SwiftAVPlayerLegibleSubtitleTests {
    @Test(arguments: [false, true])
    func listsAndTogglesHLSSubtitles(hasSecondSubtitle: Bool) async throws {
        let server = try LegibleHLSFixture(hasSecondSubtitle: hasSecondSubtitle)
        defer { server.stop() }
        try await wait { (server.port?.rawValue ?? 0) > 0 }
        let port = try #require(server.port)
        let url = try #require(URL(string: "http://127.0.0.1:\(port.rawValue)/master.m3u8"))

        let options = KSOptions()
        options.autoSelectEmbedSubtitle = false
        let engine = KSAVPlayer(url: url, options: options)
        defer {
            engine.shutdown()
            #expect(engine.tracks(mediaType: .subtitle).isEmpty)
        }
        engine.prepareToPlay()
        try await wait { engine.isReadyToPlay || engine.player.currentItem?.status == .failed }
        let item = try #require(engine.player.currentItem)
        let ready = engine.isReadyToPlay
        try #require(ready, "AVPlayer item error: \(String(describing: item.error))")

        let group = try #require(try await item.asset.loadMediaSelectionGroup(for: .legible))
        try #require(group.allowsEmptySelection)
        let defaultOption = try #require(group.defaultOption)
        #expect(defaultOption.extendedLanguageTag == "en")

        let audio = engine.tracks(mediaType: .audio)
        #expect(Set(audio.compactMap(\.languageCode)) == ["en", "de"])
        let subtitles = engine.tracks(mediaType: .subtitle)
        let expectedLanguages: Set<String> = hasSecondSubtitle ? ["en", "fr"] : ["en"]
        #expect(Set(subtitles.compactMap(\.languageCode)) == expectedLanguages)
        try #require(subtitles.count == expectedLanguages.count)

        let renditionIDs = (audio + subtitles).map(\.trackID)
        let itemTrackIDs = item.tracks.compactMap { $0.assetTrack?.trackID }
        #expect(!itemTrackIDs.isEmpty)
        #expect(renditionIDs.allSatisfy { $0 >= 0 })
        #expect(Set(renditionIDs).count == renditionIDs.count)
        #expect(Set(renditionIDs).isDisjoint(with: itemTrackIDs))

        #expect(subtitles.allSatisfy { !$0.isEnabled })
        #expect(item.currentMediaSelection.selectedMediaOption(in: group) == nil)

        let english = try #require(subtitles.first { $0.languageCode == "en" })
        engine.select(track: english)
        try await wait { english.isEnabled }
        #expect(item.currentMediaSelection.selectedMediaOption(in: group) == defaultOption)

        if hasSecondSubtitle {
            let french = try #require(subtitles.first { $0.languageCode == "fr" })
            french.isEnabled = false
            #expect(english.isEnabled)
            engine.select(track: french)
            try await wait { french.isEnabled && !english.isEnabled }
            #expect(item.currentMediaSelection.selectedMediaOption(in: group)?.extendedLanguageTag == "fr")
        }

        // The bridge's Off action writes false to every subtitle track.
        for track in subtitles { track.isEnabled = false }
        try await wait { subtitles.allSatisfy { !$0.isEnabled } }
        #expect(item.currentMediaSelection.selectedMediaOption(in: group) == nil)
    }

    @Test func selectedSubtitleAndExplicitOffPersistAcrossSingleItemLoopsWithoutLooperMutation() async throws {
        let server = try LegibleHLSFixture(hasSecondSubtitle: true)
        defer { server.stop() }
        try await wait { (server.port?.rawValue ?? 0) > 0 }
        let port = try #require(server.port)
        let url = try #require(URL(string: "http://127.0.0.1:\(port.rawValue)/master.m3u8"))

        // 1. With autoSelectEmbedSubtitle = false and isLoopPlay = true, a file
        // with selectable subtitles uses the single-item seek-at-EOF loop path
        // (no AVPlayerLooper replica mutations). Selecting French persists
        // across loop 1 -> 2, and explicit Off persists across loop 2 -> 3.
        let options = KSOptions()
        options.autoSelectEmbedSubtitle = false
        options.isLoopPlay = true
        let engine = KSAVPlayer(url: url, options: options)
        let loopProbe = LoopCountRecorder()
        engine.delegate = loopProbe
        engine.isMuted = true
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await wait { engine.isReadyToPlay || engine.player.currentItem?.status == .failed }
        let item1 = try #require(engine.player.currentItem)
        try #require(engine.isReadyToPlay, "AVPlayer item error: \(String(describing: item1.error))")
        #expect(engine.player.items().count == 1, "Subtitle-bearing media must disable AVPlayerLooper before configuring subtitles")

        let group = try #require(try await item1.asset.loadMediaSelectionGroup(for: .legible))
        let subtitles1 = engine.tracks(mediaType: .subtitle)
        let french1 = try #require(subtitles1.first { $0.languageCode == "fr" })
        engine.selectSubtitle(trackID: french1.trackID)
        try await wait { french1.isEnabled }
        #expect(item1.currentMediaSelection.selectedMediaOption(in: group)?.extendedLanguageTag == "fr")

        engine.play()
        try await wait("loop 1 after selecting French") { loopProbe.loopCount >= 1 }
        #expect(engine.player.currentItem === item1, "Single configured AVPlayerItem must survive loop wrap")
        #expect(engine.player.items().count == 1)
        #expect(item1.currentMediaSelection.selectedMediaOption(in: group)?.extendedLanguageTag == "fr")
        let subtitles2 = engine.tracks(mediaType: .subtitle)
        #expect(subtitles2.first(where: { $0.languageCode == "fr" })?.isEnabled == true)
        #expect(subtitles2.first(where: { $0.languageCode == "en" })?.isEnabled == false)

        // Explicitly disable subtitles on cycle #2 and verify cycle #3 stays Off.
        engine.selectSubtitleOff()
        try await wait("cycle 2 Off media selection") { item1.currentMediaSelection.selectedMediaOption(in: group) == nil }

        try await wait("loop 2 after explicit Off") { loopProbe.loopCount >= 2 }
        #expect(engine.player.currentItem === item1)
        #expect(item1.currentMediaSelection.selectedMediaOption(in: group) == nil)
        #expect(engine.tracks(mediaType: .subtitle).allSatisfy { !$0.isEnabled })
        engine.shutdown()

        // 2. With autoSelectEmbedSubtitle = true, selecting a track and then choosing
        // explicit Off must keep subtitles Off across the loop wrap.
        let autoOptions = KSOptions()
        autoOptions.autoSelectEmbedSubtitle = true
        autoOptions.isLoopPlay = true
        let autoEngine = KSAVPlayer(url: url, options: autoOptions)
        let autoLoopProbe = LoopCountRecorder()
        autoEngine.delegate = autoLoopProbe
        autoEngine.isMuted = true
        defer { autoEngine.shutdown() }
        autoEngine.prepareToPlay()
        try await wait("autoEngine ready") { autoEngine.isReadyToPlay || autoEngine.player.currentItem?.status == .failed }
        let autoItem1 = try #require(autoEngine.player.currentItem)
        try #require(autoEngine.isReadyToPlay)
        #expect(autoEngine.player.items().count == 1)
        let autoGroup = try #require(try await autoItem1.asset.loadMediaSelectionGroup(for: .legible))
        let autoSubs1 = autoEngine.tracks(mediaType: .subtitle)
        let autoEnglish = try #require(autoSubs1.first { $0.languageCode == "en" })
        autoEngine.selectSubtitle(trackID: autoEnglish.trackID)
        try await wait("autoEngine English selected") { autoEnglish.isEnabled }
        autoEngine.selectSubtitleOff()
        try await wait("autoEngine Off") { autoItem1.currentMediaSelection.selectedMediaOption(in: autoGroup) == nil }

        autoEngine.play()
        try await wait("autoEngine loop 1") { autoLoopProbe.loopCount >= 1 }
        #expect(autoEngine.player.currentItem === autoItem1)
        #expect(autoItem1.currentMediaSelection.selectedMediaOption(in: autoGroup) == nil)
        #expect(autoEngine.tracks(mediaType: .subtitle).allSatisfy { !$0.isEnabled })
    }

    @Test func sourceScopedSubtitleCommandsSurviveUnconfiguredTrackGap() async throws {
        let server = try LegibleHLSFixture(hasSecondSubtitle: true)
        defer { server.stop() }
        try await wait { (server.port?.rawValue ?? 0) > 0 }
        let port = try #require(server.port)
        let url = try #require(URL(string: "http://127.0.0.1:\(port.rawValue)/master.m3u8"))

        // 1. Issuing Off BEFORE configureSubtitleTracks finishes (when
        // tracks(.subtitle) is empty) must still record and apply Off even
        // when autoSelectEmbedSubtitle is true.
        let options = KSOptions()
        options.autoSelectEmbedSubtitle = true
        let engine = KSAVPlayer(url: url, options: options)
        defer { engine.shutdown() }
        engine.prepareToPlay()
        #expect(engine.tracks(mediaType: .subtitle).isEmpty)
        engine.selectSubtitleOff()

        try await wait("engine ready after early Off") { engine.isReadyToPlay || engine.player.currentItem?.status == .failed }
        let item1 = try #require(engine.player.currentItem)
        try #require(engine.isReadyToPlay)
        let group1 = try #require(try await item1.asset.loadMediaSelectionGroup(for: .legible))
        #expect(item1.currentMediaSelection.selectedMediaOption(in: group1) == nil)
        let subs1 = engine.tracks(mediaType: .subtitle)
        let frenchID = try #require(subs1.first { $0.languageCode == "fr" }?.trackID)
        #expect(subs1.allSatisfy { !$0.isEnabled })

        // 2. Issuing a track selection during an item swap gap (before the
        // incoming item finishes configureSubtitleTracks) must replace the
        // previous Off intent and apply French as soon as the item configures.
        let swappedItem = AVPlayerItem(url: url)
        engine.player.replaceCurrentItem(with: swappedItem)
        try #require(engine.tracks(mediaType: .subtitle).isEmpty)
        engine.selectSubtitle(trackID: frenchID)

        try await wait("swapped item configured with French") {
            engine.player.currentItem === swappedItem && !engine.tracks(mediaType: .subtitle).isEmpty
        }
        let group2 = try #require(try await swappedItem.asset.loadMediaSelectionGroup(for: .legible))
        try await wait("swapped item French selection") {
            swappedItem.currentMediaSelection.selectedMediaOption(in: group2)?.extendedLanguageTag == "fr"
        }
        #expect(engine.tracks(mediaType: .subtitle).first(where: { $0.trackID == frenchID })?.isEnabled == true)
    }

    @Test func subtitleCommandsBeforePrepareToPlaySurviveFirstPreparation() async throws {
        let server = try LegibleHLSFixture(hasSecondSubtitle: true)
        defer { server.stop() }
        try await wait { (server.port?.rawValue ?? 0) > 0 }
        let port = try #require(server.port)
        let url = try #require(URL(string: "http://127.0.0.1:\(port.rawValue)/master.m3u8"))

        // 1. With autoSelectEmbedSubtitle = true and autoplay off (unprepared),
        // calling selectSubtitleOff() BEFORE prepareToPlay() must survive first
        // preparation and keep subtitles Off.
        let offOptions = KSOptions()
        offOptions.autoSelectEmbedSubtitle = true
        let offEngine = KSAVPlayer(url: url, options: offOptions)
        defer { offEngine.shutdown() }
        offEngine.selectSubtitleOff()
        offEngine.prepareToPlay()
        try await wait("offEngine ready") { offEngine.isReadyToPlay || offEngine.player.currentItem?.status == .failed }
        let offItem = try #require(offEngine.player.currentItem)
        try #require(offEngine.isReadyToPlay)
        let offGroup = try #require(try await offItem.asset.loadMediaSelectionGroup(for: .legible))
        #expect(offItem.currentMediaSelection.selectedMediaOption(in: offGroup) == nil)
        let frenchID = try #require(offEngine.tracks(mediaType: .subtitle).first(where: { $0.languageCode == "fr" })?.trackID)

        // 2. Calling selectSubtitle(trackID:) BEFORE prepareToPlay() on an
        // unprepared engine must also survive first preparation and select French.
        let selectOptions = KSOptions()
        selectOptions.autoSelectEmbedSubtitle = false
        let selectEngine = KSAVPlayer(url: url, options: selectOptions)
        defer { selectEngine.shutdown() }
        selectEngine.selectSubtitle(trackID: frenchID)
        selectEngine.prepareToPlay()
        try await wait("selectEngine ready") { selectEngine.isReadyToPlay || selectEngine.player.currentItem?.status == .failed }
        let selectItem = try #require(selectEngine.player.currentItem)
        try #require(selectEngine.isReadyToPlay)
        let selectGroup = try #require(try await selectItem.asset.loadMediaSelectionGroup(for: .legible))
        try await wait("selectEngine French selected") {
            selectItem.currentMediaSelection.selectedMediaOption(in: selectGroup)?.extendedLanguageTag == "fr"
        }
        #expect(selectEngine.tracks(mediaType: .subtitle).first(where: { $0.trackID == frenchID })?.isEnabled == true)
    }

    @Test func selectSubtitleOffOnNoSubtitleLoopingClipKeepsLooperAndPlayheadIntact() async throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures")
        let url = fixtures.appendingPathComponent("silent.mp4")

        let options = KSOptions()
        options.isLoopPlay = true
        let engine = KSAVPlayer(url: url, options: options)
        engine.isMuted = true
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await wait("silent.mp4 ready with looper") {
            engine.isReadyToPlay && engine.player.items().count >= 2
        }
        engine.play()
        try await wait("playhead advances mid-clip") {
            engine.currentPlaybackTime >= 0.35
        }
        let itemBefore = try #require(engine.player.currentItem)
        let timeBefore = engine.currentPlaybackTime

        engine.selectSubtitleOff()

        #expect(engine.player.items().count >= 2, "Turning subtitles off on a no-subtitle clip must keep AVPlayerLooper intact")
        #expect(engine.player.currentItem === itemBefore, "Turning subtitles off must not replace a no-subtitle looping item")
        #expect(engine.currentPlaybackTime >= timeBefore - 0.05, "Turning subtitles off must not restart playhead to zero")
    }

    @Test func singleItemLoopReportsLoopCountOnlyAfterRewindSeekSucceeds() async throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures")
        let url = fixtures.appendingPathComponent("loop-subtitles.mp4")

        let options = KSOptions()
        options.isLoopPlay = true
        options.autoSelectEmbedSubtitle = false
        let engine = KSAVPlayer(url: url, options: options)
        let loopProbe = LoopCountRecorder()
        engine.delegate = loopProbe
        engine.isMuted = true
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await wait("loop-subtitles ready") { engine.isReadyToPlay }
        let item = try #require(engine.player.currentItem)
        #expect(engine.player.items().count == 1)

        // Post EOF and immediately supersede the rewind seek before it settles:
        // loopCount must NOT be incremented before or when the rewind fails/is superseded.
        engine.play()
        try await wait("playing before EOF") { engine.playbackState == .playing && engine.player.rate > 0 }
        NotificationCenter.default.post(name: .AVPlayerItemDidPlayToEndTime, object: item)
        #expect(loopProbe.loopCount == 0, "loopCount must not increment before the rewind seek finishes")
        var supersedingFinished: Bool?
        engine.seek(time: 0.5) { supersedingFinished = $0 }
        try await wait("superseding seek settles") { supersedingFinished != nil }
        #expect(loopProbe.loopCount == 0, "A superseded EOF rewind must not report a completed loop")

        // Now let an unsuperseded EOF rewind complete and verify loopCount increments on completion.
        NotificationCenter.default.post(name: .AVPlayerItemDidPlayToEndTime, object: item)
        #expect(loopProbe.loopCount == 0)
        try await wait("completed EOF rewind increments loopCount") { loopProbe.loopCount == 1 }
        #expect(engine.playbackState == .playing)
    }

    @Test func looperHandoffMidClipPreservesPlayheadRateAndSubtitleSelectionAcrossLoop() async throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures")
        let url = fixtures.appendingPathComponent("loop-subtitles.mp4")

        // 1. Playing mid-clip handoff: start with AVPlayerLooper attached,
        // advance past 0.6s at custom playbackRate, then select an embedded
        // subtitle track so `selectSubtitle(trackID:)` triggers the looper ->
        // single-item handoff mid-clip.
        let options = KSOptions()
        options.isLoopPlay = true
        options.autoSelectEmbedSubtitle = false
        let engine = KSAVPlayer(url: url, options: options)
        let loopProbe = LoopCountRecorder()
        engine.delegate = loopProbe
        engine.isMuted = true
        engine.playbackRate = 1.5
        engine.suppressAutoLooperDisableForTesting = true
        defer { engine.shutdown() }

        engine.prepareToPlay()
        try await wait("loop-subtitles ready under looper") {
            engine.isReadyToPlay && engine.player.items().count >= 2 && !engine.tracks(mediaType: .subtitle).isEmpty
        }
        let subtitleTrack = try #require(engine.tracks(mediaType: .subtitle).first)
        let looperItem = try #require(engine.player.currentItem)

        engine.play()
        try await wait("mid-clip playhead before handoff") {
            engine.playbackState == .playing && engine.currentPlaybackTime >= 0.6
        }
        let timeBeforeHandoff = engine.currentPlaybackTime

        // Trigger the real mid-clip looper -> single-item handoff.
        engine.suppressAutoLooperDisableForTesting = false
        engine.selectSubtitle(trackID: subtitleTrack.trackID)
        #expect(engine.player.items().count == 1, "Handoff must disable AVPlayerLooper and install a single standalone item")
        #expect(engine.currentPlaybackTime >= timeBeforeHandoff - 0.05,
                "Playhead must not drop to zero while handoff awaits readiness")

        // Wait for the replacement standalone item to become ready, complete its
        // readiness-gated seek, and resume playing at playbackRate.
        try await wait("standalone item ready and resumed after handoff seek") {
            guard let current = engine.player.currentItem, current !== looperItem else { return false }
            return !engine.isLooperHandoffPendingForTesting
                && engine.playbackState == .playing
                && engine.player.rate == 1.5
                && !engine.tracks(mediaType: .subtitle).isEmpty
        }
        let standaloneItem = try #require(engine.player.currentItem)
        let nativeTimeAfterHandoff = standaloneItem.currentTime().seconds
        #expect(nativeTimeAfterHandoff >= timeBeforeHandoff - 0.15,
                "Handoff seek must preserve mid-clip playhead (got \(nativeTimeAfterHandoff), expected >= \(timeBeforeHandoff - 0.15))")
        let group = try #require(try await standaloneItem.asset.loadMediaSelectionGroup(for: .legible))
        #expect(standaloneItem.currentMediaSelection.selectedMediaOption(in: group) != nil)
        #expect(engine.tracks(mediaType: .subtitle).first(where: { $0.trackID == subtitleTrack.trackID })?.isEnabled == true)

        // Verify the selected subtitle persists across the subsequent EOF loop wrap.
        try await wait("loop wrap completes after mid-clip handoff") { loopProbe.loopCount >= 1 }
        #expect(engine.player.currentItem === standaloneItem)
        #expect(standaloneItem.currentMediaSelection.selectedMediaOption(in: group) != nil)
        engine.shutdown()

        // 2. Paused mid-clip handoff: turning subtitles off while paused mid-clip
        // must preserve the playhead and stay paused (never auto-play).
        let pausedOptions = KSOptions()
        pausedOptions.isLoopPlay = true
        pausedOptions.autoSelectEmbedSubtitle = true
        let pausedEngine = KSAVPlayer(url: url, options: pausedOptions)
        pausedEngine.isMuted = true
        pausedEngine.suppressAutoLooperDisableForTesting = true
        defer { pausedEngine.shutdown() }

        pausedEngine.prepareToPlay()
        try await wait("pausedEngine ready under looper") {
            pausedEngine.isReadyToPlay && pausedEngine.player.items().count >= 2 && !pausedEngine.tracks(mediaType: .subtitle).isEmpty
        }
        let pausedLooperItem = try #require(pausedEngine.player.currentItem)
        var seekFinished: Bool?
        pausedEngine.seek(time: 0.8) { seekFinished = $0 }
        try await wait("paused mid-clip seek settles") { seekFinished == true }
        pausedEngine.pause()
        try #require(pausedEngine.playbackState == .paused)

        pausedEngine.suppressAutoLooperDisableForTesting = false
        pausedEngine.selectSubtitleOff()
        try await wait("paused standalone handoff settles") {
            guard let current = pausedEngine.player.currentItem, current !== pausedLooperItem else { return false }
            return !pausedEngine.isLooperHandoffPendingForTesting
                && pausedEngine.playbackState == .paused
                && pausedEngine.player.rate == 0
                && !pausedEngine.tracks(mediaType: .subtitle).isEmpty
        }
        let pausedStandalone = try #require(pausedEngine.player.currentItem)
        #expect(pausedEngine.player.items().count == 1)
        #expect(abs(pausedStandalone.currentTime().seconds - 0.8) < 0.15,
                "Paused handoff must preserve the 0.8s playhead (got \(pausedStandalone.currentTime().seconds))")
        let pausedGroup = try #require(try await pausedStandalone.asset.loadMediaSelectionGroup(for: .legible))
        #expect(pausedStandalone.currentMediaSelection.selectedMediaOption(in: pausedGroup) == nil)
        #expect(pausedEngine.playbackState == .paused)
        #expect(pausedEngine.player.rate == 0)
    }

    @Test func clampedSeekableCMTimeAvoidsGapsExcludedEndsAndSubTickRounding() throws {
        let rangeA = CMTimeRange(
            start: CMTime(seconds: 0, preferredTimescale: 600),
            duration: CMTime(seconds: 10, preferredTimescale: 600)
        )
        let rangeB = CMTimeRange(
            start: CMTime(seconds: 20, preferredTimescale: 600),
            duration: CMTime(seconds: 10, preferredTimescale: 600)
        )
        let disjoint = [rangeA, rangeB]

        // Inside range stays exact and strictly contained in rangeA.
        let inside = try #require(KSAVPlayer.clampedSeekableCMTime(5.0, in: disjoint))
        #expect(CMTimeRangeContainsTime(rangeA, time: inside))
        #expect(abs(inside.seconds - 5.0) < 0.002)

        // Gap target closer to rangeA clamps strictly inside rangeA (not in gap, not at excluded end).
        let nearA = try #require(KSAVPlayer.clampedSeekableCMTime(12.0, in: disjoint))
        #expect(CMTimeRangeContainsTime(rangeA, time: nearA))
        #expect(CMTimeCompare(nearA, rangeA.end) < 0)

        // Gap target closer to rangeB clamps to rangeB.start and is contained in rangeB.
        let nearB = try #require(KSAVPlayer.clampedSeekableCMTime(17.0, in: disjoint))
        #expect(CMTimeRangeContainsTime(rangeB, time: nearB))
        #expect(CMTimeCompare(nearB, rangeB.start) == 0)

        // Target at excluded upper bound stays strictly contained inside rangeB.
        let atEnd = try #require(KSAVPlayer.clampedSeekableCMTime(30.0, in: disjoint))
        #expect(CMTimeRangeContainsTime(rangeB, time: atEnd))
        #expect(CMTimeCompare(atEnd, rangeB.end) < 0)

        // Target before first range clamps to rangeA.start.
        let before = try #require(KSAVPlayer.clampedSeekableCMTime(-3.0, in: disjoint))
        #expect(CMTimeRangeContainsTime(rangeA, time: before))
        #expect(CMTimeCompare(before, rangeA.start) == 0)

        // Sub-tick range (1/90000 s, smaller than a 600Hz tick): the resulting
        // CMTime must STILL satisfy CMTimeRangeContainsTime without rounding outside.
        let subTickRange = CMTimeRange(
            start: CMTime(value: 1000, timescale: 90_000),
            duration: CMTime(value: 1, timescale: 90_000)
        )
        for target in [0.0, 1000.0 / 90_000.0, 1000.9 / 90_000.0, 1001.0 / 90_000.0, 1.0] {
            let clamped = try #require(KSAVPlayer.clampedSeekableCMTime(target, in: [subTickRange]))
            #expect(CMTimeRangeContainsTime(subTickRange, time: clamped),
                    "Clamped CMTime \(clamped) for target \(target) must lie inside sub-tick range")
        }

        // Empty or invalid/zero-duration ranges return nil.
        #expect(KSAVPlayer.clampedSeekableCMTime(5.0, in: [CMTimeRange]()) == nil)
        #expect(KSAVPlayer.clampedSeekableCMTime(5.0, in: [.invalid, .zero]) == nil)
        #expect(KSAVPlayer.clampedSeekableCMTime(.nan, in: disjoint) == nil)
    }

    @Test func deinitAndReentrantSupersessionSettlePendingHandoffSeekCleanly() async throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures")
        let url = fixtures.appendingPathComponent("loop-subtitles.mp4")

        // 1. Deinit settles a pending handoff user seek completion with `false`.
        // Hold the replacement item unready so the pending handoff (not the
        // ordinary seek path) deterministically owns the completion.
        var deinitSeekResult: Bool?
        do {
            let options = KSOptions()
            options.isLoopPlay = true
            options.autoSelectEmbedSubtitle = false
            let engine = KSAVPlayer(url: url, options: options)
            engine.isMuted = true
            engine.suppressAutoLooperDisableForTesting = true
            engine.makeReplacementItemForTesting = { UnreadyHandoffItem(asset: AVMutableComposition()) }
            engine.prepareToPlay()
            try await wait("deinit test ready under looper") {
                engine.isReadyToPlay && engine.player.items().count >= 2 && !engine.tracks(mediaType: .subtitle).isEmpty
            }
            let sub = try #require(engine.tracks(mediaType: .subtitle).first)
            engine.suppressAutoLooperDisableForTesting = false
            engine.selectSubtitle(trackID: sub.trackID)
            try #require(engine.isLooperHandoffPendingForTesting)
            engine.seek(time: 1.0) { deinitSeekResult = $0 }
            try #require(engine.hasPendingHandoffSeekCompletionForTesting)
            try #require(engine.playbackState != .seeking)
            // Drop `engine` while the handoff seek is still pending (no shutdown() call).
            withExtendedLifetime(engine) {}
        }
        try await wait("deinit settles pending handoff seek") { deinitSeekResult != nil }
        #expect(deinitSeekResult == false)

        // 2. If a cancelled handoff seek completion synchronously starts a newer
        // seek, the older superseding seek must abort and NEVER overwrite it.
        let options = KSOptions()
        options.isLoopPlay = true
        options.autoSelectEmbedSubtitle = false
        let engine = KSAVPlayer(url: url, options: options)
        engine.isMuted = true
        engine.suppressAutoLooperDisableForTesting = true
        engine.makeReplacementItemForTesting = { UnreadyHandoffItem(asset: AVMutableComposition()) }
        defer { engine.shutdown() }
        engine.prepareToPlay()
        try await wait("reentrant test ready under looper") {
            engine.isReadyToPlay && engine.player.items().count >= 2 && !engine.tracks(mediaType: .subtitle).isEmpty
        }
        let sub = try #require(engine.tracks(mediaType: .subtitle).first)
        engine.suppressAutoLooperDisableForTesting = false
        engine.selectSubtitle(trackID: sub.trackID)
        try #require(engine.isLooperHandoffPendingForTesting)

        var performedTargets: [TimeInterval] = []
        var handoffResult: Bool?
        var olderResult: Bool?
        var newerResult: Bool?

        engine.seek(time: 1.0) { finished in
            handoffResult = finished
            engine.seek(time: 1.5, performSeek: { target, done in
                performedTargets.append(target)
                done(true)
            }) { newerResult = $0 }
        }
        try #require(engine.hasPendingHandoffSeekCompletionForTesting)
        try #require(engine.playbackState != .seeking)

        // Issue an older superseding seek via `performSeek`: its cancellation of
        // the handoff completion synchronously submits the newer 1.5s seek, so
        // this 0.7s seek must abort and NEVER run its `performSeek`.
        engine.seek(time: 0.7, performSeek: { target, done in
            performedTargets.append(target)
            done(true)
        }) { olderResult = $0 }

        #expect(handoffResult == false)
        #expect(olderResult == false)
        #expect(newerResult == true)
        #expect(performedTargets == [1.5], "Older superseding seek must not overwrite a reentrant newer seek")
    }

    @Test func repeatedDeferredSeeksDuringNonSeekableHandoffRespectOriginalDeadline() async throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures")
        let url = fixtures.appendingPathComponent("loop-subtitles.mp4")

        let options = KSOptions()
        options.isLoopPlay = true
        options.autoSelectEmbedSubtitle = false
        let engine = KSAVPlayer(url: url, options: options)
        engine.isMuted = true
        engine.suppressAutoLooperDisableForTesting = true
        engine.handoffSeekableTimeoutForTesting = .milliseconds(150)
        engine.makeReplacementItemForTesting = { NonSeekableReadyItem(asset: AVURLAsset(url: url)) }
        defer { engine.shutdown() }

        engine.prepareToPlay()
        try await wait("non-seekable fallback test ready under looper") {
            engine.isReadyToPlay && engine.player.items().count >= 2 && !engine.tracks(mediaType: .subtitle).isEmpty
        }
        let sub = try #require(engine.tracks(mediaType: .subtitle).first)
        engine.play()
        try await wait("playing past 0.4s before non-seekable handoff") {
            engine.playbackState == .playing && engine.currentPlaybackTime >= 0.4
        }

        engine.suppressAutoLooperDisableForTesting = false
        engine.selectSubtitle(trackID: sub.trackID)
        try #require(engine.isLooperHandoffPendingForTesting)

        // Issue repeated deferred seeks faster than the 150ms timeout; the
        // original deadline must still expire and resume playback instead of
        // being postponed indefinitely.
        var settledResults: [Bool] = []
        let start = ContinuousClock.now
        while engine.isLooperHandoffPendingForTesting, ContinuousClock.now - start < .seconds(2) {
            engine.seek(time: 1.0) { settledResults.append($0) }
            try await Task.sleep(for: .milliseconds(35))
        }
        #expect(!engine.isLooperHandoffPendingForTesting, "Repeated deferred seeks must not postpone fallback deadline indefinitely")
        #expect(ContinuousClock.now - start < .seconds(1))
        #expect(settledResults.allSatisfy { $0 == false })
        #expect(engine.playbackState == .playing)
        #expect(engine.player.rate > 0)
    }

    @Test func looperHandoffGatesPlaybackRateExplicitSeekAndFailedSeek() async throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures")
        let url = fixtures.appendingPathComponent("loop-subtitles.mp4")

        let options = KSOptions()
        options.isLoopPlay = true
        options.autoSelectEmbedSubtitle = false
        let engine = KSAVPlayer(url: url, options: options)
        engine.isMuted = true
        engine.suppressAutoLooperDisableForTesting = true
        defer { engine.shutdown() }

        engine.prepareToPlay()
        try await wait("ready under looper for speed/seek handoff") {
            engine.isReadyToPlay && engine.player.items().count >= 2 && !engine.tracks(mediaType: .subtitle).isEmpty
        }
        let subtitleTrack = try #require(engine.tracks(mediaType: .subtitle).first)
        let looperItem = try #require(engine.player.currentItem)
        engine.play()
        try await wait("playing past 0.5s") {
            engine.playbackState == .playing && engine.currentPlaybackTime >= 0.5
        }

        // Trigger handoff, immediately change playbackRate and issue an explicit
        // user seek while the replacement item is still waiting for readiness.
        engine.suppressAutoLooperDisableForTesting = false
        engine.selectSubtitle(trackID: subtitleTrack.trackID)
        try #require(engine.isLooperHandoffPendingForTesting)

        // Changing playbackRate during a pending handoff must NOT restart native playback early.
        engine.playbackRate = 2.0
        #expect(engine.player.rate == 0, "Changing playbackRate during a pending looper handoff must not start native playback before seek")

        // Explicit seek while handoff awaits readiness updates the readiness-gated target.
        var explicitSeekResult: Bool?
        engine.seek(time: 1.2) { explicitSeekResult = $0 }
        try await wait("readiness-gated explicit seek finishes") {
            explicitSeekResult != nil && !engine.isLooperHandoffPendingForTesting
        }
        #expect(explicitSeekResult == true)
        let standalone = try #require(engine.player.currentItem)
        #expect(standalone !== looperItem)
        #expect(engine.playbackState == .playing)
        #expect(engine.player.rate == 2.0, "Latest playbackRate must be applied once handoff seek completes")
        #expect(standalone.currentTime().seconds >= 1.05, "Readiness-gated explicit seek must land near 1.2s")

        // A failed seek (`finished == false`) must NOT blindly resume `.playing`.
        var failedSeekResult: Bool?
        engine.seek(time: 0.4, performSeek: { _, complete in
            complete(false)
        }) { failedSeekResult = $0 }
        try await wait("failed seek completion") { failedSeekResult != nil }
        #expect(failedSeekResult == false)
        #expect(engine.playbackState == .paused, "Failed seek must not resume playback")
        #expect(engine.player.rate == 0)
    }

    private func wait(_ description: @autoclosure () -> String = "", timeout: Duration = .seconds(20), _ condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + timeout
        while !condition() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description())")
            try await Task.sleep(for: .milliseconds(10))
        }
    }
}

@MainActor
private final class LoopCountRecorder: MediaPlayerDelegate {
    var loopCount = 0

    func readyToPlay(player _: some MediaPlayerProtocol) {}
    func changeLoadState(player _: some MediaPlayerProtocol) {}
    func changeBuffering(player _: some MediaPlayerProtocol, progress _: Int) {}
    func playBack(player _: some MediaPlayerProtocol, loopCount: Int) {
        self.loopCount = loopCount
    }

    func finish(player _: some MediaPlayerProtocol, error _: Error?) {}
    func playerDidClear(player _: some MediaPlayerProtocol) {}
}

private final class UnreadyHandoffItem: AVPlayerItem {
    override var status: AVPlayerItem.Status { .unknown }
    override var seekableTimeRanges: [NSValue] { [] }
}

private final class NonSeekableReadyItem: AVPlayerItem {
    override var status: AVPlayerItem.Status { .readyToPlay }
    override var seekableTimeRanges: [NSValue] { [] }
}

private final class LegibleHLSFixture {
    private let queue = DispatchQueue(label: "LegibleHLSFixture")
    private let listener: NWListener
    var port: NWEndpoint.Port? { listener.port }

    init(hasSecondSubtitle: Bool) throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures")
        let french = "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"captions\",NAME=\"French\",LANGUAGE=\"fr\",DEFAULT=NO,AUTOSELECT=YES,URI=\"french.m3u8\""
        let master = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="languages",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES
        #EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="languages",NAME="German",LANGUAGE="de",DEFAULT=NO,AUTOSELECT=YES,URI="german.m3u8"
        #EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="captions",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="english.m3u8"
        \(hasSecondSubtitle ? french + "\n" : "")#EXT-X-STREAM-INF:BANDWIDTH=140000,CODECS="avc1.42c00a,mp4a.40.2,wvtt",RESOLUTION=32x32,AUDIO="languages",SUBTITLES="captions"
        muxed.m3u8

        """
        func playlist(_ segment: String) -> Data {
            Data("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.1,\n\(segment)\n#EXT-X-ENDLIST\n".utf8)
        }
        func captions(_ text: String) -> Data {
            Data("WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:126000\n\n00:00:00.000 --> 00:00:01.000\n\(text)\n".utf8)
        }
        let m3u8 = "application/vnd.apple.mpegurl"
        let routes: [String: (type: String, body: Data)] = [
            "/master.m3u8": (m3u8, Data(master.utf8)),
            "/muxed.m3u8": (m3u8, playlist("muxed.ts")),
            "/german.m3u8": (m3u8, playlist("german.ts")),
            "/english.m3u8": (m3u8, playlist("english.vtt")),
            "/french.m3u8": (m3u8, playlist("french.vtt")),
            "/muxed.ts": ("video/mp2t", try Data(contentsOf: fixtures.appendingPathComponent("muxed.ts"))),
            "/german.ts": ("video/mp2t", try Data(contentsOf: fixtures.appendingPathComponent("german.ts"))),
            "/english.vtt": ("text/vtt", captions("Hello")),
            "/french.vtt": ("text/vtt", captions("Bonjour")),
        ]

        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        listener = try NWListener(using: parameters)
        listener.newConnectionHandler = { [queue] connection in
            connection.start(queue: queue)
            Self.receive(connection, routes: routes, buffered: Data())
        }
        listener.start(queue: queue)
    }

    func stop() { listener.cancel() }

    private static func receive(_ connection: NWConnection, routes: [String: (type: String, body: Data)], buffered: Data) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 8192) { data, _, done, error in
            guard let data, error == nil else { connection.cancel(); return }
            let request = buffered + data
            let headers = String(decoding: request, as: UTF8.self)
            guard headers.contains("\r\n\r\n") else {
                if done || request.count > 16384 {
                    connection.cancel()
                } else {
                    receive(connection, routes: routes, buffered: request)
                }
                return
            }
            let startLine = headers.components(separatedBy: "\r\n")[0].split(separator: " ")
            guard startLine.count >= 2 else { connection.cancel(); return }
            let route = routes[String(startLine[1])]
            let response = route ?? (type: "text/plain", body: Data())
            let status = route == nil ? 404 : 200
            let head = "HTTP/1.1 \(status) Fixture\r\nContent-Type: \(response.type)\r\nContent-Length: \(response.body.count)\r\nConnection: close\r\n\r\n"
            let body = startLine[0] == "HEAD" ? Data() : response.body
            connection.send(content: Data(head.utf8) + body, completion: .contentProcessed { _ in connection.cancel() })
        }
    }
}
