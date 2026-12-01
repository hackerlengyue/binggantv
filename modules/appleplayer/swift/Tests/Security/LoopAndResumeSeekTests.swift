import AVFoundation
import Testing
@testable import KSPlayer

@MainActor
struct LoopAndResumeSeekTests {
    @Test func seamlessLoopResumesDemuxAndCapacityMonitorWithSubtitles() async throws {
        let url = fixture("loop-subtitles.mp4")
        let input = LoopInput(data: try Data(contentsOf: url))
        let options = LoopOptions(input: input)
        options.isLoopPlay = true
        options.hardwareDecode = false
        let item = MEPlayerItem(url: url, options: options)
        defer {
            item.shutdown()
            input.releaseRewind()
        }
        let probe = PlaybackProbe(onOpen: { input.enableRewindGate() })
        item.delegate = probe
        item.prepareToPlay()

        for cycle in 1 ... 3 {
            // Hold demux at the first read of the next pass so it cannot reach
            // EOF again before the render queues for this pass have drained.
            try await waitFor("demux rewind for cycle \(cycle)") { input.rewindCount == cycle }
            let tracks = try #require(Mirror(reflecting: item).descendant("allPlayerItemTracks") as? [any PlayerItemTrackProtocol])
            #expect(Set(tracks.map(\.mediaType)) == [.video, .audio, .subtitle])
            #expect(tracks.allSatisfy { $0.isLoopModel }, "loop flags at rewind \(cycle)")

            options.maxBufferDuration = 0
            try await waitFor("full buffers pause cycle \(cycle)") {
                sourceState(of: item) == .paused &&
                    tracks.filter { $0.mediaType != .subtitle }.allSatisfy { $0.packetCount == 0 && $0.frameCount > 0 }
            }

            try await waitFor("render completion for cycle \(cycle)") {
                guard probe.finishes < cycle else { return true }
                while item.getVideoOutputRender(force: true) != nil {}
                while item.getAudioOutputRender() != nil {}
                return false
            }
            #expect(probe.finishes == cycle)

            // Demux is still gated, so these observations are from the loop
            // callback before the next pass changes these values again.
            #expect(sourceState(of: item) == .reading, "paused demux resumes on cycle \(cycle)")
            #expect(tracks.allSatisfy { !$0.isLoopModel }, "reset every track on cycle \(cycle)")
            let capacityUpdates = probe.capacityUpdates
            try await waitFor("capacity timer after cycle \(cycle)") {
                probe.capacityUpdates > capacityUpdates
            }
            input.releaseRewind()
        }
    }

    @Test func initialMPEGTSResumeUsesAByteOffset() async throws {
        let (clock, frame) = try await firstAudioFrame(startPlayTime: 0.55)
        #expect(abs(clock - 0.55) < 0.000_001)
        // This fixture starts at 1.4 seconds. The estimated byte offset lands
        // before the PES at byte 4512, which starts at PTS 2.125333.
        #expect(frame.position == 4512)
        #expect(abs(frame.seconds - 2.125_333) < 0.000_001)
    }

    @Test(arguments: [Double.infinity, .nan, -.infinity, -1, 0])
    func invalidInitialMPEGTSResumeStartsAtBeginning(startPlayTime: Double) async throws {
        let (clock, frame) = try await firstAudioFrame(startPlayTime: startPlayTime)
        #expect(clock == 0)
        #expect(frame.position == 564)
        #expect(abs(frame.seconds - 1.4) < 0.000_001)
    }

    private func firstAudioFrame(startPlayTime: Double) async throws -> (Double, AudioFrame) {
        let options = KSOptions()
        options.startPlayTime = startPlayTime
        let item = MEPlayerItem(url: fixture("german.ts"), options: options)
        defer { item.shutdown() }
        let probe = PlaybackProbe()
        item.delegate = probe
        item.prepareToPlay()
        try await waitFor("MPEG-TS capacity monitor") { probe.capacityUpdates > 0 }
        #expect(options.formatName == "mpegts")
        var firstFrame: AudioFrame?
        try await waitFor("first MPEG-TS audio frame") {
            firstFrame = item.getAudioOutputRender()
            return firstFrame != nil || probe.finishes > 0
        }
        return (item.currentPlaybackTime, try #require(firstFrame))
    }

    private func fixture(_ name: String) -> URL {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/\(name)")
    }

    private func sourceState(of item: MEPlayerItem) -> MESourceState? {
        Mirror(reflecting: item).descendant("state") as? MESourceState
    }

    private func waitFor(_ description: String, until matches: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while !matches() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
            try await Task.sleep(for: .milliseconds(5))
        }
    }
}

private final class PlaybackProbe: MEPlayerDelegate {
    private let onOpen: () -> Void
    private(set) var capacityUpdates = 0
    private(set) var finishes = 0

    init(onOpen: @escaping () -> Void = {}) {
        self.onOpen = onOpen
    }

    func sourceDidOpened(_ item: MEPlayerItem) { onOpen() }

    func sourceDidChange(_: MEPlayerItem, loadingState: LoadingState) { capacityUpdates += 1 }
    func sourceDidFinished(_: MEPlayerItem) { finishes += 1 }
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { Issue.record("Demux failed: \(error)") }
    func sourceDidChange(oldBitRate: Int64, newBitrate: Int64) {}
}

private final class LoopOptions: KSOptions {
    let input: LoopInput

    init(input: LoopInput) {
        self.input = input
        super.init()
    }

    override func process(url: URL) -> AbstractAVIOContext? { input }
    override func videoFrameMaxCount(fps: Float, naturalSize: CGSize, isLive: Bool) -> UInt8 { 64 }
    override func audioFrameMaxCount(fps: Float, channelCount: Int) -> UInt8 { 128 }
}

private final class LoopInput: AbstractAVIOContext {
    private let data: Data
    private var position = 0
    private var gateEnabled = false
    private let rewindLock = NSLock()
    private var rewinds = 0
    private let rewindGate = DispatchSemaphore(value: 0)

    init(data: Data) {
        self.data = data
        super.init(bufferSize: 4096)
    }

    var rewindCount: Int { rewindLock.withLock { rewinds } }

    // Called on the demux queue after FFmpeg's initial format probing.
    func enableRewindGate() { gateEnabled = true }
    func releaseRewind() { rewindGate.signal() }

    override func read(buffer: UnsafePointer<UInt8>?, size: Int32) -> Int32 {
        guard let buffer, position < data.count else { return AVError.eof.code }
        let end = min(position + Int(size), data.count)
        data.copyBytes(to: UnsafeMutablePointer(mutating: buffer), from: position ..< end)
        let count = end - position
        position = end
        return Int32(count)
    }

    override func seek(offset: Int64, whence: Int32) -> Int64 {
        guard whence == SEEK_SET, (0 ... Int64(data.count)).contains(offset) else { return -1 }
        let target = Int(offset)
        // The fast-start fixture has interleaved packets. Only a rewind to a
        // new playback pass crosses from the second half into the first.
        if gateEnabled, position > data.count / 2, target < data.count / 2 {
            rewindLock.withLock { rewinds += 1 }
            _ = rewindGate.wait(timeout: .now() + 30)
        }
        position = target
        return offset
    }

    override func fileSize() -> Int64 { Int64(data.count) }
}
