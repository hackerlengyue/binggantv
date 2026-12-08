import AppKit

/// An `NSWindow` whose visibility, minimization and occlusion the test
/// supplies. In a headless `swift test` process a real window never reports
/// itself visible or unoccluded, so display-sleep assertions could not be
/// exercised against one.
public final class PlaybackTestWindow: NSWindow {
    public var testIsVisible = true
    public var testIsMiniaturized = false
    public var testOcclusionState: NSWindow.OcclusionState = [.visible]

    override public var isVisible: Bool { testIsVisible }
    override public var isMiniaturized: Bool { testIsMiniaturized }
    override public var occlusionState: NSWindow.OcclusionState { testOcclusionState }

    /// Moves the window off screen the way `orderOut` does: not visible and
    /// no longer in the window server's visible set.
    public func orderOutForTest() {
        testIsVisible = false
        testOcclusionState = []
    }

    /// Brings the window back on screen.
    public func orderFrontForTest() {
        testIsVisible = true
        testOcclusionState = [.visible]
    }
}
