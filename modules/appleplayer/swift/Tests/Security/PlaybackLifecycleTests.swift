import AppKit
import AVFoundation
import Libavcodec
import Libavformat
import Libavutil
import QuartzCore
import Testing
import VideoToolbox
@testable import KSPlayer

@Suite(.mediaFixture)
struct PlaybackLifecycleTests {
    @Test func seekPublishesFlushBeforeWakingThePacketQueueAndKeepsTheFirstIDR() throws {
        let asset = try makeH264Track()
        let options = KSOptions()
        options.hardwareDecode = false
        options.decoderOptions["threads"] = "1"
        let track = AsyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: 4, options: options)
        track.decode()
        defer { track.shutdown() }

        track.putPacket(packet: try makeIDR(asset: asset, timestamp: 0))
        try #require(waitUntil { track.frameCount == 1 })
        #expect(track.getOutputRender()?.timestamp == 0)

        let queue = track.packetQueue
        let queueLocked = DispatchSemaphore(value: 0)
        let releaseQueue = DispatchSemaphore(value: 0)
        let flushed = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            // The push predicate runs under the queue condition. Keep it
            // locked until the seek publishes its target.
            queue.push(Packet()) {
                queueLocked.signal()
                _ = releaseQueue.wait(timeout: .now() + 20)
                return false
            }
        }
        try #require(queueLocked.wait(timeout: .now() + 15) == .success)
        Thread.detachNewThread {
            track.flushDecodedFrames(seekTarget: 1)
            flushed.signal()
        }
        let publishedBeforeQueueWake = waitUntil { track.seekTime == 1 }
        releaseQueue.signal()
        try #require(flushed.wait(timeout: .now() + 15) == .success)
        #expect(publishedBeforeQueueWake)

        // There is no second packet to mask a dropped keyframe or flush
        // delayed decoder output. The first IDR must produce the frame.
        track.putPacket(packet: try makeIDR(asset: asset, timestamp: 2))
        try #require(waitUntil { track.frameCount == 1 })
        #expect(track.getOutputRender()?.timestamp == 2)

        track.isEndOfFile = true
        try #require(waitUntil { track.isDrained })
        track.flushDecodedFrames(seekTarget: 3)
        track.putPacket(packet: try makeIDR(asset: asset, timestamp: 4))
        try #require(waitUntil { track.frameCount == 1 })
        #expect(track.getOutputRender()?.timestamp == 4)
    }

    @Test func seekCutoffEndsAtNonKeyPacketStartingANewTimestampEpoch() throws {
        let asset = try makeH264Track()
        let options = KSOptions()
        options.hardwareDecode = false
        options.decoderOptions["threads"] = "1"
        let track = SyncPlayerItemTrack<VideoVTBFrame>(mediaType: .video, frameCapacity: 8, options: options)
        track.timestampsMayDiscontinue = true
        track.decode()
        defer { track.shutdown() }
        track.flushDecodedFrames(seekTarget: 10)

        track.putPacket(packet: try makeIDR(asset: asset, timestamp: 9))
        #expect(track.seekTime == 10)
        let firstNewPacket = try makeIDR(asset: asset, timestamp: 1)
        // Simulate the HLS demuxer marking the first packet after the DTS
        // reset as non-key. Keep independently decodable bytes for the test.
        let core = try #require(firstNewPacket.corePacket)
        core.pointee.flags &= ~AV_PKT_FLAG_KEY
        #expect(!firstNewPacket.isKeyFrame)
        track.putPacket(packet: firstNewPacket)
        track.putPacket(packet: try makeIDR(asset: asset, timestamp: 2))
        track.isEndOfFile = true

        #expect(track.seekTime == 0)
        #expect(track.getOutputRender()?.timestamp == 1)
        #expect(track.getOutputRender()?.timestamp == 2)
        #expect(track.getOutputRender() == nil)
    }

    @Test func codecParametersSurviveFreeingTheInputContext() throws {
        var input = avformat_alloc_context()
        defer {
            if let input { avformat_free_context(input) }
        }
        let stream = try #require(avformat_new_stream(try #require(input), nil))
        let source = try #require(stream.pointee.codecpar)
        source.pointee.codec_type = AVMEDIA_TYPE_AUDIO
        source.pointee.codec_id = AV_CODEC_ID_PCM_S16LE
        source.pointee.sample_rate = 48_000
        source.pointee.format = AV_SAMPLE_FMT_S16.rawValue

        let bytes = try #require(av_mallocz(3 + Int(AV_INPUT_BUFFER_PADDING_SIZE))).assumingMemoryBound(to: UInt8.self)
        bytes[0] = 12
        bytes[1] = 34
        bytes[2] = 56
        source.pointee.extradata = bytes
        source.pointee.extradata_size = 3
        let sideData = try #require(av_packet_side_data_new(
            &source.pointee.coded_side_data, &source.pointee.nb_coded_side_data, AV_PKT_DATA_SKIP_SAMPLES, 10, 0
        ))
        let sideBytes = try #require(sideData.pointee.data)
        sideBytes.initialize(repeating: 0, count: 10)
        sideBytes[0] = 42

        let map = try #require(av_malloc(2 * MemoryLayout<AVChannelCustom>.stride))
            .bindMemory(to: AVChannelCustom.self, capacity: 2)
        map.initialize(repeating: AVChannelCustom(), count: 2)
        map[0].id = AV_CHAN_FRONT_LEFT
        map[1].id = AV_CHAN_FRONT_RIGHT
        source.pointee.ch_layout = AVChannelLayout(order: AV_CHANNEL_ORDER_CUSTOM, nb_channels: 2,
                                                  u: .init(map: map), opaque: nil)

        let track = try #require(FFmpegAssetTrack(stream: stream, selectionChanged: {}))
        let copy = track.codecpar.pointee
        try #require(copy.extradata != bytes)
        try #require(copy.coded_side_data != sideData)
        try #require(copy.coded_side_data?.pointee.data != sideBytes)
        try #require(copy.ch_layout.u.map != map)
        track.detachStream()
        avformat_free_context(input)
        input = nil

        var codec: UnsafeMutablePointer<AVCodecContext>? = try track.createContext(options: KSOptions(), hardwareDecode: false)
        defer { avcodec_free_context(&codec) }
        let context = try #require(codec)
        #expect(context.pointee.extradata_size == 3)
        #expect(Array(UnsafeBufferPointer(start: context.pointee.extradata, count: 3)) == [12, 34, 56])
        #expect(copy.coded_side_data?.pointee.data?.pointee == 42)
        #expect(copy.ch_layout.u.map?[1].id == AV_CHAN_FRONT_RIGHT)
    }

    @MainActor @Test func metalViewKeepsItsBackingLayerInsideALayerBackedWindow() throws {
        let parent = NSView(frame: CGRect(x: 0, y: 0, width: 160, height: 90))
        parent.wantsLayer = true
        let view = MetalView()
        view.frame = parent.bounds
        let window = NSWindow(contentRect: parent.bounds, styleMask: [.borderless], backing: .buffered, defer: false)
        window.contentView = parent
        parent.addSubview(view)
        parent.layoutSubtreeIfNeeded()
        #expect(view.wantsLayer)
        let layer = try #require(view.metalLayer)
        #expect(view.layer === layer)
        #expect(layer.contentsScale == window.backingScaleFactor)
        #expect(layer.framebufferOnly)

        // A caller can still assign an unexpected layer. The render path
        // should skip drawing safely if that happens.
        view.layer = CALayer()
        #expect(view.metalLayer == nil)
        view.clear()
    }

    @Test func ffmpegDecoderReleasesNativeReferencesOnDeinitAndConcurrentShutdown() throws {
        let track = try makeH264Track()
        let options = KSOptions()
        options.hardwareDecode = false
        for explicitShutdown in [false, true] {
            var decoder: FFmpegDecode? = FFmpegDecode(assetTrack: track, options: options)
            let unreferenced = DispatchSemaphore(value: 0)
            try installCodecReleaseProbe(try #require(decoder), signal: unreferenced)
            #expect(unreferenced.wait(timeout: .now()) == .timedOut)
            if explicitShutdown {
                let live = try #require(decoder)
                DispatchQueue.concurrentPerform(iterations: 20) { index in
                    if index.isMultiple(of: 2) { live.doFlushCodec() } else { live.shutdown() }
                }
            }
            decoder = nil
            #expect(unreferenced.wait(timeout: .now() + 15) == .success)
            #expect(unreferenced.wait(timeout: .now()) == .timedOut)
        }
    }

    @Test(.enabled(if: VTIsHardwareDecodeSupported(kCMVideoCodecType_H264)))
    func videoToolboxDecoderRetiresItsSessionOnce() throws {
        for explicitShutdown in [false, true] {
            let track = try makeH264Track()
            let session = try #require(DecompressionSession(assetTrack: track, options: KSOptions()))
            let retired = DispatchSemaphore(value: 0)
            var decoder: VideoToolboxDecode? = VideoToolboxDecode(session: session) { retired.signal() }
            #expect(retired.wait(timeout: .now()) == .timedOut)
            if explicitShutdown {
                let live = try #require(decoder)
                DispatchQueue.concurrentPerform(iterations: 20) { _ in live.shutdown() }
            }
            weak var released = decoder
            decoder = nil
            #expect(released == nil)
            #expect(retired.wait(timeout: .now() + 15) == .success)
            #expect(retired.wait(timeout: .now()) == .timedOut)
        }
    }

    @Test func videoResamplerShutsDownOnDeinitAndSerializesConversionWithShutdown() throws {
        var input = av_frame_alloc()
        defer { av_frame_free(&input) }
        let frame = try #require(input)
        frame.pointee.format = AV_PIX_FMT_YUV420P.rawValue
        frame.pointee.width = 64
        frame.pointee.height = 48
        try #require(av_frame_get_buffer(frame, 32) == 0)

        let released = DispatchSemaphore(value: 0)
        var resampler: ResamplerReleaseProbe? = ResamplerReleaseProbe(signal: released)
        #expect(resampler?.transfer(frame: frame.pointee)?.size == CGSize(width: 32, height: 24))
        resampler = nil
        #expect(released.wait(timeout: .now() + 15) == .success)

        let live = VideoSwresample(dstWidth: 32, dstHeight: 24, isDovi: false)
        #expect(live.transfer(frame: frame.pointee) != nil)
        DispatchQueue.concurrentPerform(iterations: 20) { index in
            if index.isMultiple(of: 2) { _ = live.transfer(frame: frame.pointee) } else { live.shutdown() }
        }
        #expect(live.transfer(frame: frame.pointee) == nil)
    }

    @MainActor @Test func sharePlayCountdownFiresAndFinishesReplacementShutdownAndDeinitOnce() async throws {
        let options = KSOptions()
        options.videoDisable = true
        let url = URL(fileURLWithPath: "/unused")
        var player: KSMEPlayer? = KSMEPlayer(url: url, options: options)
        var completions: [Int] = []
        player?.scheduleBufferingCountdown(dueDate: Date(timeIntervalSinceNow: -1)) { completions.append(1) }
        let deadline = Date(timeIntervalSinceNow: 15)
        while completions.isEmpty, Date() < deadline {
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(completions == [1])

        player?.scheduleBufferingCountdown(dueDate: Date(timeIntervalSinceNow: 0.5)) { completions.append(2) }
        player?.scheduleBufferingCountdown(dueDate: Date(timeIntervalSinceNow: 0.5)) { completions.append(3) }
        #expect(completions == [1, 2])
        player?.shutdown()
        player?.shutdown()
        #expect(completions == [1, 2, 3])

        player = KSMEPlayer(url: url, options: options)
        let queued = DispatchSemaphore(value: 0)
        Thread.detachNewThread { [weak player] in
            player?.scheduleBufferingCountdown(dueDate: Date(timeIntervalSinceNow: 0.5)) { completions.append(4) }
            queued.signal()
        }
        try #require(queued.wait(timeout: .now() + 15) == .success)
        player = nil
        #expect(completions == [1, 2, 3, 4])
        try await Task.sleep(for: .milliseconds(550))
        #expect(completions == [1, 2, 3, 4])
    }
}

private func waitUntil(_ condition: () -> Bool) -> Bool {
    let deadline = Date(timeIntervalSinceNow: 15)
    repeat {
        if condition() { return true }
        Thread.sleep(forTimeInterval: 0.005)
    } while Date() < deadline
    return false
}

private func makeH264Track() throws -> FFmpegAssetTrack {
    var config = try #require(Data(base64Encoded: "AULADP/hABhnQsAM2QEBOwEQAAADABAAAAMDKPFCpIABAAVoy4PLIA=="))
    return try config.withUnsafeMutableBytes { bytes in
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_VIDEO
        parameters.codec_id = AV_CODEC_ID_H264
        parameters.format = AV_PIX_FMT_NV12.rawValue
        parameters.width = 256
        parameters.height = 144
        parameters.extradata = bytes.bindMemory(to: UInt8.self).baseAddress
        parameters.extradata_size = Int32(bytes.count)
        return try #require(FFmpegAssetTrack(codecpar: parameters))
    }
}

private func makeIDR(asset: FFmpegAssetTrack, timestamp: Int64) throws -> Packet {
    // A single x264 baseline access unit with SPS, PPS, and IDR NAL units.
    let sample = try #require(Data(base64Encoded: "AAAAGGdCwAzZAQE7ARAAAAMAEAAAAwMo8UKkgAAAAAVoy4PLIAAAAINliIQEvEYoAAqLxwABKNjgAC+tJycnJycnJycnJycnJycnXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXgA=="))
    let packet = Packet()
    let core = try #require(packet.corePacket)
    try #require(av_new_packet(core, Int32(sample.count)) == 0)
    sample.copyBytes(to: try #require(core.pointee.data), count: sample.count)
    core.pointee.flags = AV_PKT_FLAG_KEY
    core.pointee.pts = timestamp
    core.pointee.dts = timestamp
    packet.assetTrack = asset
    return packet
}

private func installCodecReleaseProbe(_ decoder: FFmpegDecode, signal: DispatchSemaphore) throws {
    // Attach an FFmpeg-owned buffer with a release callback. This observes
    // avcodec_free_context directly without exposing the pointer in production.
    let context = try #require(Mirror(reflecting: decoder).descendant("codecContext") as? UnsafeMutablePointer<AVCodecContext>)
    try #require(context.pointee.hw_device_ctx == nil)
    let memory = try #require(av_malloc(1))
    let opaque = Unmanaged.passRetained(signal)
    guard let ref = av_buffer_create(memory.assumingMemoryBound(to: UInt8.self), 1, { opaque, data in
        av_free(data)
        if let opaque { Unmanaged<DispatchSemaphore>.fromOpaque(opaque).takeRetainedValue().signal() }
    }, opaque.toOpaque(), 0) else {
        av_free(memory)
        opaque.release()
        Issue.record("Could not allocate the codec release probe")
        return
    }
    context.pointee.hw_device_ctx = ref
}

private final class ResamplerReleaseProbe: VideoSwresample {
    private let signal: DispatchSemaphore

    init(signal: DispatchSemaphore) {
        self.signal = signal
        super.init(dstWidth: 32, dstHeight: 24, isDovi: false)
    }

    override func shutdown() {
        super.shutdown()
        signal.signal()
    }
}
