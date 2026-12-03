import PlaybackTestSupport
import Testing

struct MediaFixtureTrait: TestTrait, SuiteTrait, TestScoping {
    var isRecursive: Bool { true }

    func scopeProvider(for test: Test, testCase: Test.Case?) -> Self? {
        testCase == nil ? nil : self
    }

    func provideScope(for test: Test, testCase: Test.Case?, performing function: @Sendable () async throws -> Void) async throws {
        try await withMediaFixture(function)
    }
}

extension Trait where Self == MediaFixtureTrait {
    static var mediaFixture: Self { Self() }
}
