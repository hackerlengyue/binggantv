import Foundation
import Testing
@testable import KSPlayer

private final class EmptyInput: AbstractAVIOContext {
    let closed: DispatchSemaphore
    let released: DispatchSemaphore

    init(bufferSize: Int32, closed: DispatchSemaphore, released: DispatchSemaphore) {
        self.closed = closed
        self.released = released
        super.init(bufferSize: bufferSize)
    }

    override func read(buffer: UnsafePointer<UInt8>?, size: Int32) -> Int32 { AVError.eof.code }
    override func close() { closed.signal() }
    deinit { released.signal() }
}

private final class EmptyInputOptions: KSOptions {
    var bufferSize: Int32 = 4096
    let closed = DispatchSemaphore(value: 0)
    let released = DispatchSemaphore(value: 0)

    override func process(url: URL) -> AbstractAVIOContext? {
        EmptyInput(bufferSize: bufferSize, closed: closed, released: released)
    }
}

@Suite(.mediaFixture)
struct CustomIOTests {
    @MainActor @Test(arguments: [0, 4096] as [Int32])
    func unsuccessfulOpenClosesAndReleasesItsInput(bufferSize: Int32) async throws {
        let options = EmptyInputOptions()
        options.bufferSize = bufferSize
        let item = MEPlayerItem(url: URL(fileURLWithPath: "/empty-custom-input"), options: options)
        defer { item.shutdown() }
        item.prepareToPlay()
        try await eventually("custom input closing") { options.closed.wait(timeout: .now()) == .success }
        try await eventually("custom input release") { options.released.wait(timeout: .now()) == .success }
        #expect(options.closed.wait(timeout: .now()) == .timedOut)
    }
}
