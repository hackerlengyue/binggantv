import AVFoundation
import Testing
@testable import KSPlayer

private final class LegacyVideoOutput: VideoOutput {
    weak var renderSource: OutputRenderSourceDelegate?
    weak var displayLayerDelegate: DisplayLayerDelegate?
    var options: KSOptions
    let displayLayer = AVSampleBufferDisplayLayer()
    var pixelBuffer: PixelBufferProtocol? { nil }
    var readCount = 0

    init(options: KSOptions) { self.options = options }
    func invalidate() {}
    func readNextFrame() { readCount += 1 }
    func pause() {}
    func flush() {}
    func play() {}
}

@Test @MainActor
func legacyVideoOutputUsesItsOrdinaryFrameReaderForPausedSeek() {
    let legacy = LegacyVideoOutput(options: KSOptions())
    let output: any VideoOutput = legacy
    let frame = VideoVTBFrame(fps: 24, isDovi: false)
    var results = [Bool]()
    output.presentPausedSeekFrame(frame, isCurrent: { false }) { results.append($0) }
    #expect(legacy.readCount == 0)
    output.presentPausedSeekFrame(frame, isCurrent: { true }) { results.append($0) }
    #expect(legacy.readCount == 1)
    #expect(results == [false, true])
}
