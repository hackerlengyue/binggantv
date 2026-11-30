import Foundation
import Metal
import Testing
@testable import KSPlayer

/// Minimal `ObjectQueueItem` so buffer behaviour can be exercised without
/// building real packets.
private struct TestItem: ObjectQueueItem {
    var timebase = Timebase.defaultValue
    var timestamp: Int64
    var duration: Int64 = 1
    var position: Int64 = 0
    var size: Int32 = 0
}

/// Fills `buffer` from a background thread and reports whether the push returned.
/// A capped buffer must block the producer once full, so the test thread can
/// never be the one pushing into a full buffer.
private final class Producer {
    private let buffer: CircularBuffer<TestItem>
    private let done = DispatchSemaphore(value: 0)

    init(_ buffer: CircularBuffer<TestItem>) {
        self.buffer = buffer
    }

    func push(timestamp: Int64, onValidation: (() -> Void)? = nil) {
        Thread {
            self.buffer.push(TestItem(timestamp: timestamp)) {
                onValidation?()
                return true
            }
            self.done.signal()
        }.start()
    }

    /// Pushes `count` items, waiting for room between them so the next push is
    /// what blocks.
    func fill(count: Int) {
        for index in 0 ..< count {
            push(timestamp: Int64(index))
            #expect(waitForReturn(timeout: 1), "push to an available slot should return")
        }
    }

    func waitForReturn(timeout: TimeInterval) -> Bool {
        done.wait(timeout: .now() + timeout) == .success
    }
}

/// Covers the Wave2-Audit-02 reliability fixes: bounded packet queues and the
/// non-crashing Metal device/library accessors.
struct ReliabilityTests {
    // MARK: - CircularBuffer maxCapacity

    @Test func testMaxCapacityIsRoundedUpToPowerOfTwoAndNeverBelowInitial() {
        #expect(CircularBuffer<TestItem>(initialCapacity: 256, maxCapacity: 4096).maxCapacity == 4096)
        // 300 rounds up to the next power of two.
        #expect(CircularBuffer<TestItem>(initialCapacity: 16, maxCapacity: 300).maxCapacity == 512)
        // A ceiling below the initial capacity is ignored rather than trapping.
        #expect(CircularBuffer<TestItem>(initialCapacity: 256, maxCapacity: 8).maxCapacity == 256)
        // 0 keeps unbounded growth.
        #expect(CircularBuffer<TestItem>(initialCapacity: 16).maxCapacity == 0)
        #expect(CircularBuffer<TestItem>(initialCapacity: 16, maxCapacity: Int.min).maxCapacity == 0)
        #expect(CircularBuffer<TestItem>(initialCapacity: 0, maxCapacity: 1).maxCapacity == 1)
        #expect(CircularBuffer<TestItem>(initialCapacity: 1, maxCapacity: Int.max).maxCapacity == 1 << (Int.bitWidth - 2))
    }

    @Test func testExpandingBufferStopsDoublingAtMaxCapacity() {
        let buffer = CircularBuffer<TestItem>(initialCapacity: 2, expanding: true, maxCapacity: 8)
        #expect(buffer.maxCount == 2)
        defer { buffer.shutdown() }
        let producer = Producer(buffer)
        // Filling exactly to the ceiling is fine; growth must stop there.
        producer.fill(count: 8)
        #expect(buffer.count == 8)
        #expect(buffer.maxCount == 8, "buffer doubled past maxCapacity")

        // The next push must block instead of growing the buffer again.
        producer.push(timestamp: 8)
        #expect(!producer.waitForReturn(timeout: 0.3), "capped push did not block")
        #expect(buffer.maxCount == 8, "buffer doubled while blocked")

        // ...and popping one item must release it.
        #expect(buffer.pop()?.timestamp == 0)
        #expect(producer.waitForReturn(timeout: 3), "pop did not wake the blocked producer")
        #expect(buffer.maxCount == 8, "buffer doubled after the pop")
        #expect(buffer.count == 8)
        #expect((1 ... 8).map { _ in buffer.pop()?.timestamp } == (1 ... 8).map { Int64($0) })
    }

    @Test func testFlushCancelsProducerBlockedBeforeAppend() {
        let buffer = CircularBuffer<TestItem>(initialCapacity: 1, maxCapacity: 1)
        defer { buffer.shutdown() }
        let producer = Producer(buffer)
        producer.fill(count: 1)

        let enteredWait = DispatchSemaphore(value: 0)
        producer.push(timestamp: 99) { enteredWait.signal() }
        #expect(enteredWait.wait(timeout: .now() + 1) == .success)
        buffer.flush()
        #expect(producer.waitForReturn(timeout: 1))
        #expect(buffer.pop() == nil, "a packet from before the seek crossed the flush")

        producer.push(timestamp: 100)
        #expect(producer.waitForReturn(timeout: 1))
        #expect(buffer.pop()?.timestamp == 100)
    }

    @Test func testSingleSlotFrameQueueWakesConsumer() {
        let buffer = CircularBuffer<TestItem>(initialCapacity: 1, expanding: false)
        defer { buffer.shutdown() }
        let capacityFreed = DispatchSemaphore(value: 0)
        let producer = Producer(buffer)
        Thread {
            #expect(buffer.pop(wait: true)?.timestamp == 42)
            capacityFreed.signal()
        }.start()
        producer.push(timestamp: 42)
        #expect(capacityFreed.wait(timeout: .now() + 1) == .success)
        #expect(producer.waitForReturn(timeout: 1))
    }

    @Test func testShutdownWakesProducerBlockedAtMaxCapacity() {
        let buffer = CircularBuffer<TestItem>(initialCapacity: 2, expanding: true, maxCapacity: 4)
        let producer = Producer(buffer)
        producer.fill(count: 4)
        #expect(buffer.count == 4)

        producer.push(timestamp: 99)
        #expect(!producer.waitForReturn(timeout: 0.3), "capped push did not block")

        buffer.shutdown()
        #expect(producer.waitForReturn(timeout: 3), "shutdown did not wake the blocked producer")
        #expect(buffer.maxCount == 4)
        #expect(buffer.count == 0)
    }

    @Test func testNonExpandingBufferBlocksInsteadOfGrowing() {
        // One slot below full so the test thread never blocks on its own push.
        let buffer = CircularBuffer<TestItem>(initialCapacity: 4, expanding: false)

        func pushUntilFull() -> Int {
            var pushed = 0
            while buffer.count < buffer.maxCount - 1 {
                buffer.push(TestItem(timestamp: Int64(pushed)))
                pushed += 1
                if pushed > 8 {
                    break
                }
            }
            return pushed
        }
        pushUntilFull()
        let capacity = buffer.maxCount
        #expect(capacity == 4)
        #expect(buffer.count == 3)

        // A consumed slot is reusable, and freeing it never resizes the buffer.
        #expect(buffer.pop() != nil)
        buffer.push(TestItem(timestamp: 42))
        #expect(buffer.count == 3)
        #expect(buffer.maxCount == capacity)
    }

    // MARK: - Metal optional device/library

    @Test func testMetalRenderAccessorsAreOptionalAndSafeToProbe() {
        // Both are optionals now: nil on a headless machine, populated on a Mac
        // with Metal. Probing them must never crash.
        let device: MTLDevice? = MetalRender.device
        let library: MTLLibrary? = MetalRender.library
        if device == nil {
            #expect(library == nil, "a library without a device is impossible")
            // Pipeline construction fails softly instead of trapping.
            #expect(MetalRender.makePipelineState(fragmentFunction: "displayTexture") == nil)
        }
        #expect(MetalRender.makePipelineState(fragmentFunction: "missingTestFragment") == nil)
        // Degenerate input must not trap either way.
        #expect(MetalRender.textures(formats: [], widths: [], heights: [], buffers: [], lineSizes: []).isEmpty)
    }
}
