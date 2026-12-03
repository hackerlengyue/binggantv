import AVFoundation
import Testing
@testable import KSPlayer

private final class DecoderProbe: MEPlayerDelegate {
    private let lock = NSLock()
    private var failure: NSError?
    private(set) var playableBeforeEOF = false
    private(set) var finished = false
    var error: NSError? { lock.withLock { failure } }

    func sourceDidOpened(_: MEPlayerItem) {}
    func sourceDidChange(_: MEPlayerItem, loadingState: LoadingState) {
        playableBeforeEOF = playableBeforeEOF || (loadingState.isPlayable && !loadingState.isEndOfFile)
    }
    func sourceDidFailed(_: MEPlayerItem, error: NSError) { lock.withLock { failure = error } }
    func sourceDidFinished(_: MEPlayerItem) { finished = true }
    func sourceDidChange(oldBitRate _: Int64, newBitrate _: Int64) {}
}

private final class SmallVideoQueueOptions: KSOptions {
    weak var videoCapacity: SyncPlayerItemTrack<VideoVTBFrame>?
    override func videoFrameMaxCount(fps: Float, naturalSize: CGSize, isLive: Bool) -> UInt8 { 4 }

    override func playable(capacitys: [CapacityProtocol], isFirst: Bool, isSeek: Bool) -> LoadingState {
        videoCapacity = capacitys.first { $0.mediaType == .video } as? SyncPlayerItemTrack<VideoVTBFrame>
        return super.playable(capacitys: capacitys, isFirst: isFirst, isSeek: isSeek)
    }
}

// This test shares only synchronized operations on the queue. Each pushed frame
// belongs to the producer until publication and is never mutated afterwards.
private final class RateTestQueue: CircularBuffer<VideoVTBFrame>, @unchecked Sendable {}

@MainActor
@Suite(.mediaFixture)
struct SwiftMEPlayerReliabilityTests {
    private func fixture(_ name: String) -> URL {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Fixtures/\(name)")
    }

    private func waitFor(_ description: String, until ready: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while !ready() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
            try await Task.sleep(for: .milliseconds(5))
        }
    }

    @Test func failedAACPlaysFiniteVideoWithVideoClock() async throws {
        let options = SmallVideoQueueOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = true // Demux must wait for render space before it can reach EOF.
        options.decoderOptions["dual_mono_mode"] = "invalid"
        options.videoDelay = -60
        let item = MEPlayerItem(url: fixture("variants.mp4"), options: options)
        let probe = DecoderProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()
        try await waitFor("playable video before EOF") { probe.playableBeforeEOF }
        #expect(item.assetTracks.contains { $0.mediaType == .audio && $0.isEnabled })
        item.setVideoPlaybackRunning(true)
        var lastTime = -1.0
        try await waitFor("paced video to reach EOF") {
            if let frame = item.getVideoOutputRender(force: false) {
                item.setVideo(time: frame.cmtime, position: frame.position)
                lastTime = frame.seconds
            }
            return probe.finished
        }
        #expect(lastTime >= 2.8)
        #expect(item.mainClock().time.seconds == lastTime)
        #expect(probe.error == nil)
    }

    @Test(arguments: ["audioOnly", "videoOnly", "failedVideo", "both"])
    func requiredDecoderFailureReportsError(_ scenario: String) async throws {
        let options = KSOptions()
        options.hardwareDecode = false
        if scenario != "videoOnly", scenario != "failedVideo" {
            options.decoderOptions["dual_mono_mode"] = "invalid" // AAC only
        }
        if scenario != "audioOnly" {
            options.decoderOptions["extern_huff"] = "invalid" // MJPEG only
        }
        let file: String
        switch scenario {
        case "audioOnly": file = "german.ts"
        case "videoOnly": file = "silent.mp4"
        default: file = "variants.mp4"
        }
        let item = MEPlayerItem(url: fixture(file), options: options)
        let probe = DecoderProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()
        try await waitFor("terminal decoder error") { probe.error != nil }
        #expect(probe.error?.code == KSPlayerErrorCode.codecContextCreate.rawValue)
        #expect(!probe.finished)
    }

    @Test(arguments: [false, true])
    func softwareDecoderRendersEveryReorderedFrameAtEOF(synchronous: Bool) async throws {
        // A 12-frame, 10 fps H.264 MP4 generated with libx264 -bf 2 -x264-params b-adapt=0.
        // Keep the small fixture inline so the test needs no encoder or external executable.
        let data = try #require(Data(base64Encoded: Self.reorderedVideo, options: .ignoreUnknownCharacters))
        let url = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString + ".mp4")
        try data.write(to: url)
        defer { try? FileManager.default.removeItem(at: url) }
        let options = SmallVideoQueueOptions()
        options.hardwareDecode = false
        options.syncDecodeVideo = synchronous
        options.decoderOptions["threads"] = "1"
        let item = MEPlayerItem(url: url, options: options)
        let probe = DecoderProbe()
        item.delegate = probe
        defer { item.shutdown() }
        item.prepareToPlay()
        // Leave the four final frames queued. Publishing frame 12 fills the
        // bounded queue and the drain cannot return until the seek wakes it.
        var rendered = 0
        try await waitFor("full render queue during EOF drain") {
            while rendered < 8, item.getVideoOutputRender(force: true) != nil { rendered += 1 }
            guard let video = options.videoCapacity else { return false }
            return rendered == 8 && video.isEndOfFile && video.packetCount == 0 && video.frameCount == 4
        }
        var seekResult: Bool?
        item.seek(time: 0) { seekResult = $0 }
        try await waitFor("seek to interrupt EOF drain") { seekResult != nil }
        try #require(seekResult == true)

        var timestamps: [Int64] = []
        try await waitFor("all reordered frames and track completion") {
            while let frame = item.getVideoOutputRender(force: true) {
                timestamps.append(CMTimeConvertScale(frame.cmtime, timescale: 10, method: .default).value)
            }
            return probe.finished
        }
        #expect(timestamps == Array(Int64(0) ... 11))
        #expect(probe.error == nil)
    }

    private static let reorderedVideo = """
    AAAAIGZ0eXBpc29tAAACAGlzb21pc28yYXZjMW1wNDEAAAAIZnJlZQAAALZtZGF0AAAAD2WIhAAQ//73gb8yy2Q/uQAAAAhB
    miNsQQ/+4AAAAAhBnkF4hv+6gQAAAAgBnmJqQ3+6gAAAAA5BmmZJqEFomUwIIf/+4QAAAApBnoRFESw3/7qBAAAACAGepWpD
    f7qBAAAADkGaqUmoQWyZTAh///7hAAAACkGex0UVLDf/uoAAAAAIAZ7oakN/uoAAAAAPQZrrSahBbJlMFEw3//7hAAAACAGf
    CmpDf7qAAAADsW1vb3YAAABsbXZoZAAAAAAAAAAAAAAAAAAAA+gAAASwAAEAAAEAAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAA
    AAAAAQAAAAAAAAAAAAAAAAAAQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAIAAALbdHJhawAAAFx0a2hkAAAAAwAA
    AAAAAAAAAAAAAQAAAAAAAASwAAAAAAAAAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAAAAAAAQAAAAAAAAAAAAAAAAAAQAAAAAAQ
    AAAAEAAAAAAAJGVkdHMAAAAcZWxzdAAAAAAAAAABAAAEsAAACAAAAQAAAAACU21kaWEAAAAgbWRoZAAAAAAAAAAAAAAAAAAA
    KAAAADAAVcQAAAAAAC1oZGxyAAAAAAAAAAB2aWRlAAAAAAAAAAAAAAAAVmlkZW9IYW5kbGVyAAAAAf5taW5mAAAAFHZtaGQA
    AAABAAAAAAAAAAAAAAAkZGluZgAAABxkcmVmAAAAAAAAAAEAAAAMdXJsIAAAAAEAAAG+c3RibAAAAL5zdHNkAAAAAAAAAAEA
    AACuYXZjMQAAAAAAAAABAAAAAAAAAAAAAAAAAAAAAAAQABAASAAAAEgAAAAAAAAAARVMYXZjNjMuMjQuMTAwIGxpYngyNjQA
    AAAAAAAAAAAAABj//wAAADRhdmNDAWQACv/hABdnZAAKrNlewEQAAAMABAAAAwBQPEiWWAEABmjr48siwP34+AAAAAAQcGFz
    cAAAAAEAAAABAAAAFGJ0cnQAAAAAAAAEiAAAAAAAAAAYc3R0cwAAAAAAAAABAAAADAAABAAAAAAUc3RzcwAAAAAAAAABAAAA
    AQAAAFhjdHRzAAAAAAAAAAkAAAABAAAIAAAAAAEAABAAAAAAAgAABAAAAAABAAAQAAAAAAIAAAQAAAAAAQAAEAAAAAACAAAE
    AAAAAAEAAAwAAAAAAQAABAAAAAAcc3RzYwAAAAAAAAABAAAAAQAAAAwAAAABAAAARHN0c3oAAAAAAAAAAAAAAAwAAAATAAAA
    DAAAAAwAAAAMAAAAEgAAAA4AAAAMAAAAEgAAAA4AAAAMAAAAEwAAAAwAAAAUc3RjbwAAAAAAAAABAAAAMAAAAGJ1ZHRhAAAA
    Wm1ldGEAAAAAAAAAIWhkbHIAAAAAAAAAAG1kaXJhcHBsAAAAAAAAAAAAAAAALWlsc3QAAAAlqXRvbwAAAB1kYXRhAAAAAQAA
    AABMYXZmNjMuMTYuMTAw
    """

    @Test nonisolated func concurrentFPSPublicationWhileQueueIsActive() {
        let queue = RateTestQueue()
        let workers = DispatchGroup()
        for worker in 0 ..< 4 {
            workers.enter()
            Thread.detachNewThread {
                defer { workers.leave() }
                for index in 0 ..< 4096 {
                    switch worker {
                    case 0:
                        queue.fps = index.isMultiple(of: 2) ? 23.976 : 59.94
                    case 1:
                        queue.push(VideoVTBFrame(fps: 24, isDovi: false))
                    case 2:
                        _ = queue.pop()
                    default:
                        let fps = queue.fps
                        #expect(fps == 24 || fps == 23.976 || fps == 59.94)
                    }
                }
            }
        }
        #expect(workers.wait(timeout: .now() + 20) == .success)
        #expect(queue.fps == 59.94)
    }
}
