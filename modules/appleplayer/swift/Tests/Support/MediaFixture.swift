import Darwin
import Foundation

private let fixtureLockQueue = DispatchQueue(label: "appleplayer.test.media-fixture")
private let fixtureLockURL = FileManager.default.temporaryDirectory
    .appendingPathComponent("kankan-appleplayer-media-fixture.lock")

/// Both test targets share a single permit, even when SwiftPM runs them
/// in separate processes. Wait off the main actor and cooperative executor.
public func withMediaFixture(_ run: @Sendable () async throws -> Void) async throws {
    let descriptor: Int32 = try await withCheckedThrowingContinuation { continuation in
        fixtureLockQueue.async {
            let descriptor = open(fixtureLockURL.path, O_CREAT | O_RDWR | O_CLOEXEC, S_IRUSR | S_IWUSR)
            guard descriptor >= 0 else {
                continuation.resume(throwing: POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO))
                return
            }
            while flock(descriptor, LOCK_EX) != 0 {
                let error = errno
                if error == EINTR { continue }
                close(descriptor)
                continuation.resume(throwing: POSIXError(POSIXErrorCode(rawValue: error) ?? .EIO))
                return
            }
            continuation.resume(returning: descriptor)
        }
    }
    defer { close(descriptor) }
    try Task.checkCancellation()
    try await run()
}
