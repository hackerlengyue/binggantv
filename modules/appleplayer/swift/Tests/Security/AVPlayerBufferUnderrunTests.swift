import AVFoundation
import os
import Testing
@testable import KSPlayer

@MainActor
@Suite(.mediaFixture, .serialized)
struct AVPlayerBufferUnderrunTests {
    @Test func bufferUnderrunWithForceAVSyncOffPreservesPlayingIntentAndResumes() async throws {
        let url = fixture("long-gop-av.mp4")
        let options = KSOptions()
        options.forceAVSync = false
        options.isLoopPlay = true
        let layer = KSPlayerLayer(url: url, isAutoPlay: false, options: options)
        let engine = KSAVPlayer(url: url, options: options)
        layer.player = engine
        let observer = LayerStateRecorder()
        layer.delegate = observer
        defer { layer.stop() }

        layer.prepareToPlay()
        try await waitFor("AVPlayer ready and playable") {
            engine.isReadyToPlay && engine.loadState == .playable
        }
        // Even with forceAVSync == false, AVPlayer must wait in
        // `.waitingToPlayAtSpecifiedRate` on stalls instead of dropping into `.paused`.
        try #require(engine.player.automaticallyWaitsToMinimizeStalling)

        layer.play()
        try await waitFor("AVPlayer playing") {
            layer.state == .bufferFinished && engine.playbackState == .playing && engine.player.rate > 0
        }

        // Standard AVFoundation stall (`waitingToPlayAtSpecifiedRate` / `.toMinimizeStalls`)
        // reports `.buffering` without publishing `.paused`, and resumes on `.playing`.
        observer.states.removeAll()
        engine.applyTimeControlStatus(
            .waitingToPlayAtSpecifiedRate,
            rate: 1.0,
            reasonForWaitingToPlay: .toMinimizeStalls,
            automaticallyWaitsToMinimizeStalling: true,
            isPlaybackBufferEmpty: true,
            isPlaybackLikelyToKeepUp: false,
            isPlaybackBufferFull: false
        )
        #expect(engine.playbackState == .playing)
        #expect(engine.isPlaying)
        #expect(engine.loadState == .loading)
        #expect(layer.state == .buffering)
        #expect(!observer.states.contains(.paused))

        engine.applyTimeControlStatus(
            .playing,
            rate: 1.0,
            automaticallyWaitsToMinimizeStalling: true,
            isPlaybackBufferEmpty: false,
            isPlaybackLikelyToKeepUp: true,
            isPlaybackBufferFull: false
        )
        #expect(engine.loadState == .playable)
        #expect(engine.playbackState == .playing)
        #expect(layer.state == .bufferFinished)

        // Defensive fallback if `automaticallyWaitsToMinimizeStalling` is explicitly false:
        // Order A: buffer empties first, then AVFoundation drops timeControlStatus to .paused.
        engine.player.automaticallyWaitsToMinimizeStalling = false
        observer.states.removeAll()
        engine.applyBufferState(isPlaybackBufferEmpty: true, isPlaybackLikelyToKeepUp: false, isPlaybackBufferFull: false)
        engine.player.pause()
        engine.applyTimeControlStatus(
            .paused,
            rate: 0,
            automaticallyWaitsToMinimizeStalling: false,
            isPlaybackBufferEmpty: true,
            isPlaybackLikelyToKeepUp: false,
            isPlaybackBufferFull: false
        )
        #expect(engine.playbackState == .playing)
        #expect(engine.isPlaying)
        #expect(engine.loadState == .loading)
        #expect(layer.state == .buffering)
        #expect(!observer.states.contains(.paused))

        // Refilling the buffer must resume playback automatically.
        engine.applyBufferState(isPlaybackBufferEmpty: false, isPlaybackLikelyToKeepUp: true, isPlaybackBufferFull: false)
        #expect(engine.loadState == .playable)
        #expect(engine.playbackState == .playing)
        #expect(engine.player.rate > 0)
        #expect(layer.state == .bufferFinished)

        // Order B: timeControlStatus == .paused arrives before isPlaybackBufferEmpty KVO
        // while the item's buffer is empty.
        observer.states.removeAll()
        engine.applyTimeControlStatus(
            .paused,
            rate: 0,
            automaticallyWaitsToMinimizeStalling: false,
            isPlaybackBufferEmpty: true,
            isPlaybackLikelyToKeepUp: false,
            isPlaybackBufferFull: false
        )
        #expect(engine.playbackState == .playing)
        #expect(engine.isPlaying)
        #expect(engine.loadState == .loading)
        #expect(layer.state == .buffering)
        #expect(!observer.states.contains(.paused))

        // Refilling again resumes cleanly.
        engine.applyBufferState(isPlaybackBufferEmpty: false, isPlaybackLikelyToKeepUp: true, isPlaybackBufferFull: false)
        #expect(engine.loadState == .playable)
        #expect(engine.playbackState == .playing)
        #expect(engine.player.rate > 0)
        #expect(layer.state == .bufferFinished)

        // Order C: AVPlayerItemPlaybackStalled followed by .paused keeps playing intent.
        observer.states.removeAll()
        engine.handlePlaybackStalled(
            isPlaybackBufferEmpty: true,
            isPlaybackLikelyToKeepUp: false,
            isPlaybackBufferFull: false
        )
        engine.applyTimeControlStatus(
            .paused,
            rate: 0,
            automaticallyWaitsToMinimizeStalling: false,
            isPlaybackBufferEmpty: false,
            isPlaybackLikelyToKeepUp: false,
            isPlaybackBufferFull: false
        )
        #expect(engine.playbackState == .playing)
        #expect(engine.loadState == .loading)
        #expect(layer.state == .buffering)
        #expect(!observer.states.contains(.paused))
        engine.applyBufferState(isPlaybackBufferEmpty: false, isPlaybackLikelyToKeepUp: true, isPlaybackBufferFull: false)
        #expect(engine.playbackState == .playing)
        #expect(engine.player.rate > 0)
        #expect(layer.state == .bufferFinished)
    }

    @Test func explicitPauseAndPiPPauseStillPauseAndStayPaused() async throws {
        let url = fixture("long-gop-av.mp4")
        let options = KSOptions()
        options.forceAVSync = false
        options.isLoopPlay = true
        let layer = KSPlayerLayer(url: url, isAutoPlay: false, options: options)
        let engine = KSAVPlayer(url: url, options: options)
        layer.player = engine
        defer { layer.stop() }

        layer.prepareToPlay()
        try await waitFor("AVPlayer ready and playable") {
            engine.isReadyToPlay && engine.loadState == .playable
        }
        layer.play()
        try await waitFor("AVPlayer playing") {
            layer.state == .bufferFinished && engine.playbackState == .playing && engine.player.rate > 0
        }

        // System/PiP pause while buffered (not an underrun) must transition to
        // .paused via the real timeControlStatus KVO observer.
        engine.player.pause()
        try await waitFor("real KVO pause while buffered") {
            engine.playbackState == .paused && !engine.isPlaying && layer.state == .paused
        }

        // Subsequent buffer churn must not resume an explicitly paused player.
        engine.applyBufferState(isPlaybackBufferEmpty: true, isPlaybackLikelyToKeepUp: false, isPlaybackBufferFull: false)
        engine.applyBufferState(isPlaybackBufferEmpty: false, isPlaybackLikelyToKeepUp: true, isPlaybackBufferFull: false)
        #expect(engine.playbackState == .paused)
        #expect(engine.player.rate == 0)
        #expect(layer.state == .paused)

        // Explicit pause() during an active buffer underrun must also pause and stay paused.
        layer.play()
        try await waitFor("AVPlayer resumed") {
            layer.state == .bufferFinished && engine.playbackState == .playing && engine.player.rate > 0
        }
        engine.applyBufferState(isPlaybackBufferEmpty: true, isPlaybackLikelyToKeepUp: false, isPlaybackBufferFull: false)
        #expect(layer.state == .buffering)

        layer.pause()
        #expect(engine.playbackState == .paused)
        #expect(layer.state == .paused)
        engine.applyBufferState(isPlaybackBufferEmpty: false, isPlaybackLikelyToKeepUp: true, isPlaybackBufferFull: false)
        #expect(engine.playbackState == .paused)
        #expect(engine.player.rate == 0)
        #expect(layer.state == .paused)

        // PiP pause while buffering followed by a buffer refill reaching the
        // main actor BEFORE the queued timeControlStatus == .paused KVO handler:
        // refill must NEVER call player.play() and undo the PiP pause.
        layer.play()
        try await waitFor("AVPlayer resumed again") {
            layer.state == .bufferFinished && engine.playbackState == .playing && engine.player.rate > 0
        }
        try #require(engine.player.automaticallyWaitsToMinimizeStalling)
        engine.applyBufferState(isPlaybackBufferEmpty: true, isPlaybackLikelyToKeepUp: false, isPlaybackBufferFull: false)
        #expect(engine.loadState == .loading)
        #expect(layer.state == .buffering)

        // Hold back the wrapper's real timeControlStatus KVO delivery while
        // waiting for the native AVQueuePlayer to actually settle into
        // `.paused` / `rate == 0`, then deliver the refill callback before
        // releasing the queued KVO handler. This avoids racing the native
        // status transition while deterministically proving refill runs while
        // the wrapper still holds `.playing`.
        let heldKVO = OSAllocatedUnfairLock(initialState: [@MainActor () -> Void]())
        engine.setTimeControlDispatchForTesting { work in
            heldKVO.withLock { $0.append(work) }
        }
        defer { engine.setTimeControlDispatchForTesting(nil) }

        engine.player.pause()
        try await waitFor("native AVPlayer settles to paused while KVO is held") {
            engine.player.timeControlStatus == .paused
                && engine.player.rate == 0
                && !heldKVO.withLock { $0.isEmpty }
        }
        try #require(engine.playbackState == .playing, "Held KVO must keep wrapper in .playing until refill runs")

        // Deliver the refill callback BEFORE releasing the held KVO handler.
        engine.applyBufferState(isPlaybackBufferEmpty: false, isPlaybackLikelyToKeepUp: true, isPlaybackBufferFull: false)
        #expect(engine.player.rate == 0, "Buffer refill must not restart playback after a PiP pause")
        #expect(engine.player.timeControlStatus == .paused)

        // Release the held KVO callbacks and verify the wrapper settles to `.paused`.
        engine.setTimeControlDispatchForTesting(nil)
        let queuedCallbacks = heldKVO.withLock { callbacks -> [@MainActor () -> Void] in
            let copy = callbacks
            callbacks.removeAll()
            return copy
        }
        for callback in queuedCallbacks {
            callback()
        }
        try await waitFor("released KVO settles PiP pause") {
            engine.playbackState == .paused && !engine.isPlaying && layer.state == .paused && engine.player.rate == 0
        }
    }

    @Test func automaticWaitingReasonsKeepLoadingUntilAVPlayerPlaysOrPauses() async throws {
        let url = fixture("long-gop-av.mp4")
        let options = KSOptions()
        options.isLoopPlay = true
        let layer = KSPlayerLayer(url: url, isAutoPlay: false, options: options)
        let engine = KSAVPlayer(url: url, options: options)
        layer.player = engine
        let observer = LayerStateRecorder()
        layer.delegate = observer
        defer { layer.stop() }

        layer.prepareToPlay()
        try await waitFor("AVPlayer ready and playable") {
            engine.isReadyToPlay && engine.loadState == .playable
        }
        layer.play()
        try await waitFor("AVPlayer playing") {
            layer.state == .bufferFinished && engine.playbackState == .playing && engine.player.rate > 0
        }

        // Buffering-related waiting reasons (including evaluatingBufferingRate,
        // noItemToPlay, and nil while waiting) must map to .loading even when
        // the item's buffer is not empty, and must stay .loading across buffer
        // refill callbacks until AVFoundation reports .playing or .paused.
        let bufferingReasons: [AVPlayer.WaitingReason?] = [
            .evaluatingBufferingRate,
            .toMinimizeStalls,
            .noItemToPlay,
            nil,
        ]
        for reason in bufferingReasons {
            observer.states.removeAll()
            engine.applyTimeControlStatus(
                .waitingToPlayAtSpecifiedRate,
                rate: 0,
                reasonForWaitingToPlay: reason,
                automaticallyWaitsToMinimizeStalling: true,
                isPlaybackBufferEmpty: false,
                isPlaybackLikelyToKeepUp: true,
                isPlaybackBufferFull: false
            )
            #expect(engine.playbackState == .playing)
            #expect(engine.loadState == .loading)
            #expect(layer.state == .buffering)
            #expect(!observer.states.contains(.paused))

            // Refill / likelyToKeepUp callbacks must not clear .loading while
            // AVFoundation is still waiting to play.
            engine.applyBufferState(
                isPlaybackBufferEmpty: false,
                isPlaybackLikelyToKeepUp: true,
                isPlaybackBufferFull: true
            )
            #expect(engine.loadState == .loading)
            #expect(layer.state == .buffering)

            // Transitioning to .playing clears the wait cleanly.
            engine.applyTimeControlStatus(
                .playing,
                rate: 1.0,
                reasonForWaitingToPlay: nil,
                automaticallyWaitsToMinimizeStalling: true,
                isPlaybackBufferEmpty: false,
                isPlaybackLikelyToKeepUp: true,
                isPlaybackBufferFull: false
            )
            #expect(engine.loadState == .playable)
            #expect(engine.playbackState == .playing)
            #expect(layer.state == .bufferFinished)
        }

        // Pausing out of an evaluatingBufferingRate wait transitions cleanly to .paused.
        engine.applyTimeControlStatus(
            .waitingToPlayAtSpecifiedRate,
            rate: 0,
            reasonForWaitingToPlay: .evaluatingBufferingRate,
            automaticallyWaitsToMinimizeStalling: true,
            isPlaybackBufferEmpty: false,
            isPlaybackLikelyToKeepUp: true,
            isPlaybackBufferFull: false
        )
        #expect(layer.state == .buffering)
        engine.applyTimeControlStatus(
            .paused,
            rate: 0,
            reasonForWaitingToPlay: nil,
            automaticallyWaitsToMinimizeStalling: true,
            isPlaybackBufferEmpty: false,
            isPlaybackLikelyToKeepUp: true,
            isPlaybackBufferFull: false
        )
        #expect(engine.playbackState == .paused)
        #expect(layer.state == .paused)
    }

    private func fixture(_ name: String) -> URL {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
    }

    private func waitFor(_ description: String, until condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(35)
        while !condition() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
            try await Task.sleep(for: .milliseconds(10))
        }
    }
}

@MainActor
private final class LayerStateRecorder: KSPlayerLayerDelegate {
    var states: [KSPlayerState] = []

    func player(layer _: KSPlayerLayer, state: KSPlayerState) {
        states.append(state)
    }

    func player(layer _: KSPlayerLayer, currentTime _: TimeInterval, totalTime _: TimeInterval) {}
    func player(layer _: KSPlayerLayer, finish _: Error?) {}
    func player(layer _: KSPlayerLayer, bufferedCount _: Int, consumeTime _: TimeInterval) {}
}
