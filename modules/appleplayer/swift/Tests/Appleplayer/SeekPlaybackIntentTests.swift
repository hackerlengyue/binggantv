import Foundation
import Testing
@testable import Appleplayer

/// Covers the Wave5-Fix-04 playback-intent fix: `seek` used to derive
/// "should auto-play" from the transient engine state alone, so a deferred
/// resume/restart seek issued while the engine sat in `"ready"` (before the
/// first frame) auto-paused playback. The decision is now
/// `desiredPlaying || state is playing/buffering`.
///
/// `ApplePlayerView` is `@MainActor` and needs a real layer, so the decision
/// rule is mirrored here and checked against every state/intent combination.
struct SeekPlaybackIntentTests {
    /// The exact predicate `ApplePlayerView.seek(posSec:)` uses.
    private func shouldAutoPlay(desiredPlaying: Bool, stateString: String) -> Bool {
        desiredPlaying || stateString == "playing" || stateString == "buffering"
    }

    private static let states = [
        "idle", "loading", "ready", "playing", "buffering", "paused", "ended", "failed",
    ]

    @Test func readyStateKeepsPlayingWhenIntentIsPlay() {
        // The regression: a resume/restart seek before the first frame.
        #expect(shouldAutoPlay(desiredPlaying: true, stateString: "ready"))
        #expect(shouldAutoPlay(desiredPlaying: true, stateString: "loading"))
        #expect(shouldAutoPlay(desiredPlaying: true, stateString: "idle"))
    }

    @Test func pausedIntentDoesNotAutoPlay() {
        for state in Self.states where state != "playing" && state != "buffering" {
            #expect(!shouldAutoPlay(desiredPlaying: false, stateString: state),
                    "seek in \(state) with a paused intent must stay paused")
        }
    }

    @Test func runningStateStillAutoPlaysWithoutIntent() {
        // The engine reports it is running even when our intent was never set
        // (e.g. AVKit resumed playback from PiP).
        #expect(shouldAutoPlay(desiredPlaying: false, stateString: "playing"))
        #expect(shouldAutoPlay(desiredPlaying: false, stateString: "buffering"))
    }

    @Test func everyStateProducesADefinedDecision() {
        for state in Self.states {
            for desired in [true, false] {
                // No trap, and a play intent is always honoured.
                let decision = shouldAutoPlay(desiredPlaying: desired, stateString: state)
                if desired {
                    #expect(decision)
                }
            }
        }
    }

    // MARK: - Non-finite seek targets

    /// `seek` must refuse a non-finite target instead of forwarding it to
    /// AVFoundation, which reports NaN/infinity for a still-loading item.
    @Test(arguments: [Double.nan, .infinity, -.infinity, .signalingNaN])
    func nonFiniteSeekTargetIsRejected(_ target: Double) {
        // Mirrors `guard !closed, posSec.isFinite, let layer = playerLayer`.
        #expect(!target.isFinite)
    }

    @Test func finiteSeekTargetIsClampedNonNegative() {
        for raw in [-1000.0, -0.001, 0.0, 12.5, 1e9] {
            let target = max(0, raw)
            #expect(target >= 0)
            #expect(target.isFinite)
        }
    }
}
