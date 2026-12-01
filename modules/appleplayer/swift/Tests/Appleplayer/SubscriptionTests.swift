import Foundation
import Testing
@testable import Appleplayer

struct SubscriptionTests {
    @MainActor @Test func closingListenerStopsSameTurnDelivery() throws {
        let view = ApplePlayerView(frame: .zero)
        defer { try? view.close() }
        let received = DispatchSemaphore(value: 0)
        let listener = view.onUpdate { _ in received.signal() }
        view.stop()
        #expect(received.wait(timeout: .now()) == .success)
        try listener.close()
        view.stop()
        #expect(received.wait(timeout: .now()) == .timedOut)
    }
}
