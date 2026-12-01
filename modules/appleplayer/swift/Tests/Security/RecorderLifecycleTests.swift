import Darwin
import Foundation
import Libavformat
import Testing
@testable import KSPlayer

struct RecorderLifecycleTests {
    @MainActor @Test func recorderClosesFailedAndStoppedOutputsWhileDemuxing() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let input = directory.appendingPathComponent("source.wav")
        try makePCMInput().write(to: input)

        let options = KSOptions()
        options.videoDisable = true
        options.syncDecodeAudio = true
        let item = MEPlayerItem(url: input, options: options)
        let gate = RecorderReadGate()
        item.delegate = gate
        defer {
            gate.allowReads.signal()
            item.shutdown()
            withExtendedLifetime(gate) {}
        }
        item.prepareToPlay()
        try #require(gate.opened.wait(timeout: .now() + 20) == .success)

        let first = directory.appendingPathComponent("first.mov")
        item.startRecord(url: first)
        try #require(try hasOpenFile(first))

        let missing = directory.appendingPathComponent("missing/wont-open.mov")
        item.startRecord(url: missing)
        #expect(!FileManager.default.fileExists(atPath: missing.path))
        #expect(try !hasOpenFile(first))

        // WebM opens its file but rejects the PCM stream when writing the header.
        let unsupported = directory.appendingPathComponent("unsupported.webm")
        item.startRecord(url: unsupported)
        #expect(FileManager.default.fileExists(atPath: unsupported.path))
        #expect(try !hasOpenFile(unsupported))

        let recorded = directory.appendingPathComponent("recorded.mov")
        item.startRecord(url: recorded)
        try #require(try hasOpenFile(recorded))
        gate.allowReads.signal()
        try #require(item.waitForAudioFrame())
        item.stopRecord()
        item.stopRecord()
        #expect(try !hasOpenFile(recorded))
        let finalized = try Data(contentsOf: recorded)
        var demuxer: UnsafeMutablePointer<AVFormatContext>?
        defer { avformat_close_input(&demuxer) }
        try #require(avformat_open_input(&demuxer, recorded.path, nil, nil) == 0)
        let packet = Packet()
        try #require(av_read_frame(demuxer, packet.corePacket) >= 0)
        #expect(packet.corePacket?.pointee.size ?? 0 > 0)

        // Keep consuming frames while FFmpeg interleaves packets on its demux
        // thread and multiple callers race recorder start and stop.
        let workers = DispatchGroup()
        let drainUntil = Date(timeIntervalSinceNow: 0.5)
        DispatchQueue.global().async(group: workers) {
            while Date() < drainUntil {
                if item.getAudioOutputRender() == nil { Thread.sleep(forTimeInterval: 0.001) }
            }
        }
        let outputs = (0 ..< 12).map { directory.appendingPathComponent("concurrent-\($0).mov") }
        DispatchQueue.concurrentPerform(iterations: outputs.count) { index in
            item.startRecord(url: outputs[index])
            item.stopRecord()
        }
        try #require(workers.wait(timeout: .now() + 20) == .success)
        for output in outputs {
            #expect(FileManager.default.fileExists(atPath: output.path))
            #expect(try !hasOpenFile(output))
        }
        #expect(try Data(contentsOf: recorded) == finalized)

        let last = directory.appendingPathComponent("shutdown.mov")
        item.startRecord(url: last)
        try #require(try hasOpenFile(last))
        item.shutdown()
        let deadline = Date(timeIntervalSinceNow: 15)
        while try hasOpenFile(last), Date() < deadline {
            Thread.sleep(forTimeInterval: 0.005)
        }
        #expect(try !hasOpenFile(last))
        item.startRecord(url: directory.appendingPathComponent("after-shutdown.mov"))
        #expect(!FileManager.default.fileExists(atPath: directory.appendingPathComponent("after-shutdown.mov").path))
    }

    private func makePCMInput() -> Data {
        let sampleBytes: UInt32 = 2 << 20
        var data = Data("RIFF".utf8)
        func append<T: FixedWidthInteger>(_ value: T) {
            withUnsafeBytes(of: value.littleEndian) { data.append(contentsOf: $0) }
        }
        append(36 + sampleBytes)
        data.append(contentsOf: "WAVEfmt ".utf8)
        append(UInt32(16)) // PCM format chunk length
        append(UInt16(1))  // PCM
        append(UInt16(1))  // mono
        append(UInt32(48_000))
        append(UInt32(96_000))
        append(UInt16(2))  // block alignment
        append(UInt16(16)) // bits per sample
        data.append(contentsOf: "data".utf8)
        append(sampleBytes)
        data.append(Data(count: Int(sampleBytes)))
        return data
    }

    private func hasOpenFile(_ url: URL) throws -> Bool {
        var file = stat()
        try #require(stat(url.path, &file) == 0, "Missing output: \(url.lastPathComponent)")
        let stride = MemoryLayout<proc_fdinfo>.stride
        let capacity = proc_pidinfo(getpid(), PROC_PIDLISTFDS, 0, nil, 0)
        try #require(capacity > 0)
        var descriptors = [proc_fdinfo](repeating: proc_fdinfo(), count: Int(capacity) / stride + 64)
        let count = descriptors.withUnsafeMutableBytes {
            proc_pidinfo(getpid(), PROC_PIDLISTFDS, 0, $0.baseAddress, Int32($0.count))
        }
        try #require(count > 0)
        return descriptors.prefix(Int(count) / stride).contains { entry in
            var descriptor = stat()
            return fstat(entry.proc_fd, &descriptor) == 0
                && descriptor.st_ino == file.st_ino && descriptor.st_dev == file.st_dev
        }
    }
}

private final class RecorderReadGate: MEPlayerDelegate {
    let opened = DispatchSemaphore(value: 0)
    let allowReads = DispatchSemaphore(value: 0)

    func sourceDidOpened(_ item: MEPlayerItem) {
        opened.signal()
        _ = allowReads.wait(timeout: .now() + 10)
    }

    func sourceDidChange(_ item: MEPlayerItem, loadingState: LoadingState) {}
    func sourceDidFailed(_ item: MEPlayerItem, error: NSError) {}
    func sourceDidFinished(_ item: MEPlayerItem) {}
    func sourceDidChange(oldBitRate: Int64, newBitrate: Int64) {}
}

private extension MEPlayerItem {
    func waitForAudioFrame() -> Bool {
        let deadline = Date(timeIntervalSinceNow: 15)
        while Date() < deadline {
            if getAudioOutputRender() != nil { return true }
            Thread.sleep(forTimeInterval: 0.005)
        }
        return false
    }
}
