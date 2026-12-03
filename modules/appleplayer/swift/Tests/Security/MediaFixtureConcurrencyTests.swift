import os
import PlaybackTestSupport
import Testing

@Test func mediaFixtureLimitsConcurrentWorkAndReleasesOnError() async {
    struct ExpectedError: Error {}
    let counts = OSAllocatedUnfairLock(initialState: (active: 0, peak: 0, completed: 0))

    await withTaskGroup(of: Void.self) { group in
        for _ in 0 ..< 8 {
            group.addTask {
                do {
                    try await withMediaFixture {
                        counts.withLock {
                            $0.active += 1
                            $0.peak = max($0.peak, $0.active)
                        }
                        defer { counts.withLock { $0.active -= 1 } }
                        try await Task.sleep(for: .milliseconds(20))
                        throw ExpectedError()
                    }
                    Issue.record("Expected the fixture body to throw")
                } catch is ExpectedError {
                    counts.withLock { $0.completed += 1 }
                } catch {
                    Issue.record(error)
                }
            }
        }
    }
    let result = counts.withLock { $0 }
    #expect(result.peak == 1)
    #expect(result.completed == 8)
}
