import AVFoundation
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

private final class FinishObserver: CodecCapacityDelegate {
    private(set) var finishCount = 0

    func codecDidFinished(track: some CapacityProtocol) {
        finishCount += 1
    }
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
            #expect(waitForReturn(timeout: 15), "push to an available slot should return")
        }
    }

    func waitForReturn(timeout: TimeInterval) -> Bool {
        done.wait(timeout: .now() + timeout) == .success
    }
}

/// Covers the Wave2-Audit-02 reliability fixes: bounded packet queues and the
/// non-crashing Metal device/library accessors.
@Suite(.mediaFixture)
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
        #expect(producer.waitForReturn(timeout: 15), "pop did not wake the blocked producer")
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
        #expect(enteredWait.wait(timeout: .now() + 15) == .success)
        buffer.flush()
        #expect(producer.waitForReturn(timeout: 15))
        #expect(buffer.pop() == nil, "a packet from before the seek crossed the flush")

        producer.push(timestamp: 100)
        #expect(producer.waitForReturn(timeout: 15))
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
        #expect(capacityFreed.wait(timeout: .now() + 15) == .success)
        #expect(producer.waitForReturn(timeout: 15))
    }

    @Test func testPacketWaitReturnsWhenEOFWasSignaledBeforePop() {
        let buffer = CircularBuffer<TestItem>()
        defer { buffer.shutdown() }
        buffer.push(TestItem(timestamp: 42))
        buffer.wake()
        #expect(buffer.pop(waitWhile: { false })?.timestamp == 42, "EOF must allow pending packets to drain")

        let returned = DispatchSemaphore(value: 0)
        Thread {
            #expect(buffer.pop(waitWhile: { false }) == nil)
            returned.signal()
        }.start()
        #expect(returned.wait(timeout: .now() + 15) == .success, "pop slept after the EOF wake")
    }

    @Test func testPacketWaitObservesEOFDuringWait() {
        let buffer = CircularBuffer<TestItem>()
        defer { buffer.shutdown() }
        let enteredWait = DispatchSemaphore(value: 0)
        let returned = DispatchSemaphore(value: 0)
        let eof = DispatchSemaphore(value: 0)
        Thread {
            #expect(buffer.pop(waitWhile: {
                enteredWait.signal()
                return eof.wait(timeout: .now()) == .timedOut
            }) == nil)
            returned.signal()
        }.start()
        #expect(enteredWait.wait(timeout: .now() + 15) == .success)
        eof.signal()
        buffer.wake()
        #expect(returned.wait(timeout: .now() + 15) == .success)
    }

    @Test func testSynchronousTrackFinishesAfterRenderingLastFrame() throws {
        let track = SyncPlayerItemTrack<AudioFrame>(mediaType: .audio, frameCapacity: 2, options: KSOptions())
        defer { track.shutdown() }
        let observer = FinishObserver()
        track.delegate = observer
        track.decode()

        #expect(track.getOutputRender() == nil)
        #expect(observer.finishCount == 0)
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48000, channels: 2))
        let frame = AudioFrame(dataSize: 0, audioFormat: format)
        track.outputRenderQueue.push(frame)
        track.isEndOfFile = true
        #expect(track.getOutputRender() === frame)
        #expect(observer.finishCount == 0)
        #expect(track.getOutputRender() == nil)
        #expect(observer.finishCount == 1)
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
        _ = pushUntilFull()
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

    @Test func testMetalTexturesKeepEachPlaneFormatAndSize() throws {
        guard MetalRender.device != nil else { return }
        let attributes = [kCVPixelBufferIOSurfacePropertiesKey: [:]] as CFDictionary
        var buffer: CVPixelBuffer?
        let result = CVPixelBufferCreate(nil, 64, 48, kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange, attributes, &buffer)
        #expect(result == kCVReturnSuccess)
        let textures = MetalRender.texture(pixelBuffer: try #require(buffer))
        try #require(textures.count == 2)
        #expect(textures[0].pixelFormat == .r8Unorm)
        #expect(textures[0].width == 64 && textures[0].height == 48)
        #expect(textures[1].pixelFormat == .rg8Unorm)
        #expect(textures[1].width == 32 && textures[1].height == 24)
    }
}

@Suite(.mediaFixture)
struct DecodeRenderRegressionTests {
    @Test func audioRenderSilencesEmptyTruncatedAndMissingPlanesWithinDestinationBounds() throws {
        let mono = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let stereo = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2))
        let sampleBytes = MemoryLayout<Float>.size

        func render(_ frame: AudioFrame, leftCapacity: Int = 4) -> (left: [Float], right: [Float], copied: Bool) {
            let state = AudioEngineRenderState()
            var next: AudioFrame? = frame
            let source = TestAudioRenderSource {
                defer { next = nil }
                return next
            }
            state.setFormat(frame.audioFormat)
            state.renderSource = source
            let buffers = AudioBufferList.allocate(maximumBuffers: 2)
            defer { free(buffers.unsafeMutablePointer) }
            var left = Array(repeating: Float(-1), count: 5)
            var right = left
            let copied = left.withUnsafeMutableBytes { leftBytes in
                right.withUnsafeMutableBytes { rightBytes in
                    buffers[0] = AudioBuffer(mNumberChannels: 1, mDataByteSize: UInt32(leftCapacity * sampleBytes), mData: leftBytes.baseAddress)
                    buffers[1] = AudioBuffer(mNumberChannels: 1, mDataByteSize: UInt32(4 * sampleBytes), mData: rightBytes.baseAddress)
                    return state.audioPlayerShouldInputData(ioData: buffers, numberOfFrames: 3)
                }
            }
            withExtendedLifetime(source) {}
            return (left, right, copied)
        }

        let empty = AudioFrame(dataSize: 0, audioFormat: stereo)
        empty.numberOfSamples = 3
        let silent = render(empty)
        #expect(!silent.copied)
        #expect(silent.left == [0, 0, 0, 0, -1])
        #expect(silent.right == [0, 0, 0, 0, -1])

        let singlePlane = AudioFrame(dataSize: 3 * sampleBytes, audioFormat: mono)
        singlePlane.numberOfSamples = 3
        singlePlane.data[0]?.withMemoryRebound(to: Float.self, capacity: 3) {
            $0.initialize(repeating: 0.5, count: 3)
        }
        let shortDestination = render(singlePlane, leftCapacity: 2)
        #expect(shortDestination.copied)
        #expect(shortDestination.left == [0.5, 0.5, -1, -1, -1])
        #expect(shortDestination.right == [0, 0, 0, 0, -1])

        let truncated = AudioFrame(dataSize: sampleBytes + 1, audioFormat: stereo)
        truncated.numberOfSamples = 3
        truncated.data[0]?.withMemoryRebound(to: Float.self, capacity: 1) { $0.initialize(to: 0.25) }
        truncated.data[0]?[sampleBytes] = 0xff
        truncated.data[1]?.deallocate()
        truncated.data[1] = nil
        let shortSource = render(truncated)
        #expect(shortSource.left == [0.25, 0, 0, 0, -1])
        #expect(shortSource.right == [0, 0, 0, 0, -1])
    }

    @Test func partialAudioQuantumPublishesLastCopiedSampleOnce() throws {
        let render = AudioEngineRenderState()
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let frame = AudioFrame(dataSize: MemoryLayout<Float>.size, audioFormat: format)
        frame.numberOfSamples = 1
        frame.data[0]?.withMemoryRebound(to: Float.self, capacity: 1) { $0.initialize(to: 0.25) }
        frame.timebase = Timebase(num: 1, den: 48_000)
        frame.timestamp = 100
        frame.duration = 1
        frame.position = 42
        var next: AudioFrame? = frame
        let source = TestAudioRenderSource {
            defer { next = nil }
            return next
        }
        render.setFormat(format)
        render.renderSource = source
        func renderTwoSamples() {
            var samples: [Float] = [-1, -1]
            samples.withUnsafeMutableBytes { bytes in
                var buffers = AudioBufferList(mNumberBuffers: 1, mBuffers: AudioBuffer(mNumberChannels: 1, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress))
                _ = withUnsafeMutablePointer(to: &buffers) {
                    render.audioPlayerShouldInputData(ioData: UnsafeMutableAudioBufferListPointer($0), numberOfFrames: 2)
                }
            }
            #expect(samples == [0.25, 0])
        }
        renderTwoSamples()
        render.audioPlayerDidRenderSample(sampleTimestamp: AudioTimeStamp())
        render.audioPlayerDidRenderSample(sampleTimestamp: AudioTimeStamp())
        #expect(source.clockTimes == [CMTime(value: 101, timescale: 48_000)])
        #expect(source.clockPositions == [42])

        next = frame
        renderTwoSamples()
        render.flush(latency: 0)
        render.audioPlayerDidRenderSample(sampleTimestamp: AudioTimeStamp())
        #expect(source.clockPositions == [42])
    }

    @Test func seiTextUsesBoundedPayloadAndLatin1Fallback() {
        for (bytes, expected): ([UInt8], String) in [
            ([0x41, 0x42], "AB"),
            ([0x41, 0, 0x42], "A"),
            ([0xc3, 0xa9], "é"),
            ([0xe9, 0, 0x41], "é"),
            ([], ""),
        ] {
            #expect(bytes.withUnsafeBufferPointer(decodeSEIText) == expected)
        }
    }

    @Test func audioFrameReturnedAcrossFlushIsDiscarded() throws {
        let render = AudioEngineRenderState()
        let format = try #require(AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1))
        let frame = AudioFrame(dataSize: MemoryLayout<Float>.size, audioFormat: format)
        frame.numberOfSamples = 1
        frame.data[0]?.withMemoryRebound(to: Float.self, capacity: 1) { $0.initialize(to: 0.5) }
        let source = TestAudioRenderSource {
            render.flush(latency: 0)
            return frame
        }
        render.setFormat(format)
        render.renderSource = source

        var sample: Float = -1
        let copied = withUnsafeMutablePointer(to: &sample) { samplePointer in
            var buffers = AudioBufferList(
                mNumberBuffers: 1,
                mBuffers: AudioBuffer(mNumberChannels: 1, mDataByteSize: UInt32(MemoryLayout<Float>.size), mData: samplePointer)
            )
            return withUnsafeMutablePointer(to: &buffers) {
                render.audioPlayerShouldInputData(ioData: UnsafeMutableAudioBufferListPointer($0), numberOfFrames: 1)
            }
        }
        #expect(!copied)
        #expect(sample == 0)
        withExtendedLifetime(source) {}
    }
}

private final class TestAudioRenderSource: OutputRenderSourceDelegate {
    private let nextFrame: () -> AudioFrame?
    private(set) var clockTimes: [CMTime] = []
    private(set) var clockPositions: [Int64] = []

    init(nextFrame: @escaping () -> AudioFrame?) {
        self.nextFrame = nextFrame
    }

    func getAudioOutputRender() -> AudioFrame? { nextFrame() }
    func getVideoOutputRender(force: Bool) -> VideoVTBFrame? { nil }
    func setAudio(time: CMTime, position: Int64) {
        clockTimes.append(time)
        clockPositions.append(position)
    }
    func setVideo(time: CMTime, position: Int64) {}
}

extension ReliabilityTests {
    @MainActor @Test func changingURLKeepsVolumeAndPlaybackRate() {
        let avOptions = KSOptions()
        avOptions.firstPlayerTypeOverride = KSAVPlayer.self
        avOptions.registerRemoteControll = false
        let layer = KSPlayerLayer(url: URL(fileURLWithPath: "/first.mp4"), isAutoPlay: false, options: avOptions)
        defer { layer.stop() }
        layer.player.playbackRate = 1.5
        layer.player.playbackVolume = 0.375
        layer.player.isMuted = true
        layer.player.contentMode = .scaleAspectFill
        layer.set(url: URL(fileURLWithPath: "/second.mp4"), options: avOptions)
        #expect(layer.player.playbackRate == 1.5)
        #expect(layer.player.playbackVolume == 0.375)
        #expect(layer.player.isMuted)
        #expect(layer.player.contentMode == .scaleAspectFill)

        // Switching player engine on URL change preserves settings too.
        let meOptions = KSOptions()
        meOptions.firstPlayerTypeOverride = KSMEPlayer.self
        meOptions.registerRemoteControll = false
        layer.set(url: URL(fileURLWithPath: "/third.mp4"), options: meOptions)
        #expect(layer.player is KSMEPlayer)
        #expect(layer.player.playbackRate == 1.5)
        #expect(layer.player.playbackVolume == 0.375)
        #expect(layer.player.isMuted)
        #expect(layer.player.contentMode == .scaleAspectFill)

        // Same-engine URL replacement on KSMEPlayer also preserves settings.
        layer.set(url: URL(fileURLWithPath: "/fourth.mp4"), options: meOptions)
        #expect(layer.player is KSMEPlayer)
        #expect(layer.player.playbackRate == 1.5)
        #expect(layer.player.playbackVolume == 0.375)
        #expect(layer.player.isMuted)
        #expect(layer.player.contentMode == .scaleAspectFill)

        // Explicit stop() still resets rate and volume back to defaults.
        layer.stop()
        #expect(layer.player.playbackRate == 1)
        #expect(layer.player.playbackVolume == 1)
    }
}
