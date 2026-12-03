//
//  Utility.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//

import AVFoundation
import CryptoKit
import SwiftUI
import UniformTypeIdentifiers

#if canImport(UIKit)
import UIKit
#else
import AppKit
#endif
open class LayerContainerView: UIView {
    #if canImport(UIKit)
    override open class var layerClass: AnyClass {
        CAGradientLayer.self
    }
    #else
    override public init(frame: CGRect) {
        super.init(frame: frame)
        layer = CAGradientLayer()
    }

    @available(*, unavailable)
    public required init?(coder _: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }
    #endif
    public var gradientLayer: CAGradientLayer {
        // swiftlint:disable force_cast
        layer as! CAGradientLayer
        // swiftlint:enable force_cast
    }
}

class GIFCreator {
    private let destination: CGImageDestination?
    private let frameProperties: CFDictionary
    private(set) var firstImage: UIImage?
    /// Fails instead of trapping when the destination cannot hold `imagesCount`
    /// frames (bad/unwritable path, zero frames).
    init?(savePath: URL, imagesCount: Int) {
        guard imagesCount > 0 else { return nil }
        try? FileManager.default.removeItem(at: savePath)
        frameProperties = [kCGImagePropertyGIFDictionary: [kCGImagePropertyGIFDelayTime: 0.25]] as CFDictionary
        guard let destination = CGImageDestinationCreateWithURL(savePath as CFURL, UTType.gif.identifier as CFString, imagesCount, nil) else {
            return nil
        }
        self.destination = destination
        let fileProperties = [kCGImagePropertyGIFDictionary: [kCGImagePropertyGIFLoopCount: 0]]
        CGImageDestinationSetProperties(destination, fileProperties as CFDictionary)
    }

    func add(image: CGImage) {
        guard let destination else { return }
        if firstImage == nil {
            firstImage = UIImage(cgImage: image)
        }
        CGImageDestinationAddImage(destination, image, frameProperties)
    }

    func finalize() -> Bool {
        guard let destination else { return false }
        return CGImageDestinationFinalize(destination)
    }
}

public extension String {
    static func systemClockTime(second: Bool = false) -> String {
        let date = Date()
        let calendar = Calendar.current
        let component = calendar.dateComponents([.hour, .minute, .second], from: date)
        if second {
            return String(format: "%02i:%02i:%02i", component.hour!, component.minute!, component.second!)
        } else {
            return String(format: "%02i:%02i", component.hour!, component.minute!)
        }
    }

    /// 把字符串时间转为对应的秒
    /// - Parameter fromStr: srt 00:02:52,184 ass 0:30:11.56 vtt 00:00.430
    /// - Returns: 秒
    func parseDuration() -> TimeInterval {
        let scanner = Scanner(string: self)

        var hour: Double = 0
        if split(separator: ":").count > 2 {
            hour = scanner.scanDouble() ?? 0.0
            _ = scanner.scanString(":")
        }

        let min = scanner.scanDouble() ?? 0.0
        _ = scanner.scanString(":")
        let sec = scanner.scanDouble() ?? 0.0
        var fraction: Double = 0.0
        if scanner.scanString(",") != nil || scanner.scanString(".") != nil {
            if let digits = scanner.scanCharacters(from: .decimalDigits), !digits.isEmpty,
               let parsed = Double("0." + digits)
            {
                fraction = parsed
            }
        }
        let total = (hour * 3600.0) + (min * 60.0) + sec + fraction
        return total.isFinite ? total : 0.0
    }

    func md5() -> String {
        Data(utf8).md5()
    }
}

public extension UIColor {
    convenience init?(assColor: String) {
        var colorString = assColor
        // 移除颜色字符串中的前缀 &H 和后缀 &
        if colorString.hasPrefix("&H") {
            colorString = String(colorString.dropFirst(2))
        }
        if colorString.hasSuffix("&") {
            colorString = String(colorString.dropLast())
        }
        if let hex = Scanner(string: colorString).scanInt(representation: .hexadecimal) {
            self.init(abgr: hex)
        } else {
            return nil
        }
    }

    convenience init(abgr hex: Int) {
        let alpha = 1 - (CGFloat(hex >> 24 & 0xFF) / 255)
        let blue = CGFloat((hex >> 16) & 0xFF)
        let green = CGFloat((hex >> 8) & 0xFF)
        let red = CGFloat(hex & 0xFF)
        self.init(red: red / 255.0, green: green / 255.0, blue: blue / 255.0, alpha: alpha)
    }

    convenience init(rgb hex: Int, alpha: CGFloat = 1) {
        let red = CGFloat((hex >> 16) & 0xFF)
        let green = CGFloat((hex >> 8) & 0xFF)
        let blue = CGFloat(hex & 0xFF)
        self.init(red: red / 255.0, green: green / 255.0, blue: blue / 255.0, alpha: alpha)
    }

    func createImage(size: CGSize = CGSize(width: 1, height: 1)) -> UIImage {
        #if canImport(UIKit)
        let rect = CGRect(origin: .zero, size: size)
        UIGraphicsBeginImageContext(rect.size)
        let context = UIGraphicsGetCurrentContext()
        context?.setFillColor(cgColor)
        context?.fill(rect)
        let image = UIGraphicsGetImageFromCurrentImageContext()
        UIGraphicsEndImageContext()
        return image!
        #else
        let image = NSImage(size: size)
        image.lockFocus()
        drawSwatch(in: CGRect(origin: .zero, size: size))
        image.unlockFocus()
        return image
        #endif
    }
}

extension AVAsset {
    /// GIF export writes every frame before finalizing; thousands of queued
    /// frames are a memory and CPU trap, not a usable GIF.
    static var maxGIFFrameCount: Int { 600 }

    static func gifError(_ description: String = "Generate Gif Failed!") -> NSError {
        NSError(domain: AVFoundationErrorDomain, code: -1, userInfo: [NSLocalizedDescriptionKey: description])
    }

    public func generateGIF(beginTime: TimeInterval, endTime: TimeInterval, interval: Double = 0.2, savePath: URL, progress: @escaping (Double) -> Void, completion: @escaping (Error?) -> Void) {
        let duration = endTime - beginTime
        guard duration.isFinite, duration > 0, interval.isFinite, interval > 0 else {
            completion(Self.gifError("Invalid GIF time range"))
            return
        }
        let frameCount = (duration / interval).rounded(.up)
        guard frameCount.isFinite, frameCount >= 1, frameCount <= Double(Self.maxGIFFrameCount),
              let count = Int(exactly: frameCount)
        else {
            completion(Self.gifError("Invalid GIF frame count"))
            return
        }
        guard let gifCreator = GIFCreator(savePath: savePath, imagesCount: count) else {
            completion(Self.gifError("Cannot create the GIF file"))
            return
        }
        let timesM = (0 ..< count).map { NSValue(time: CMTime(seconds: beginTime + Double($0) * interval)) }
        let imageGenerator = createImageGenerator()
        // `generateCGImagesAsynchronously` delivers callbacks on its own queue;
        // `i` used to be mutated unsynchronized, and a failed frame called
        // completion once per failure without ever finalizing the file.
        let stateLock = NSLock()
        var completed = 0
        var finished = false
        func finish(_ error: Error?) {
            stateLock.lock()
            guard !finished else {
                stateLock.unlock()
                return
            }
            finished = true
            let finalized = gifCreator.finalize()
            stateLock.unlock()
            if let error {
                completion(error)
            } else if finalized {
                completion(nil)
            } else {
                completion(Self.gifError())
            }
        }
        imageGenerator.generateCGImagesAsynchronously(forTimes: timesM) { _, imageRef, _, result, error in
            switch result {
            case .succeeded:
                guard let imageRef else {
                    finish(error ?? Self.gifError())
                    return
                }
                stateLock.lock()
                if finished {
                    stateLock.unlock()
                    return
                }
                gifCreator.add(image: imageRef)
                completed += 1
                let progressValue = Double(completed) / Double(count)
                let isLast = completed == count
                stateLock.unlock()
                progress(progressValue)
                if isLast {
                    finish(nil)
                }
            case .failed:
                finish(error ?? Self.gifError())
            case .cancelled:
                finish(error ?? Self.gifError("GIF generation was cancelled"))
            @unknown default:
                finish(error ?? Self.gifError())
            }
        }
    }

    private func createComposition(beginTime: TimeInterval, endTime: TimeInterval) async throws -> AVMutableComposition {
        let compositionM = AVMutableComposition()
        let audioTrackM = compositionM.addMutableTrack(withMediaType: .audio, preferredTrackID: kCMPersistentTrackID_Invalid)
        let videoTrackM = compositionM.addMutableTrack(withMediaType: .video, preferredTrackID: kCMPersistentTrackID_Invalid)
        let cutRange = CMTimeRange(start: beginTime, end: endTime)
        if let assetAudioTrack = try await loadTracks(withMediaType: .audio).first {
            try audioTrackM?.insertTimeRange(cutRange, of: assetAudioTrack, at: .zero)
        }
        if let assetVideoTrack = try await loadTracks(withMediaType: .video).first {
            try videoTrackM?.insertTimeRange(cutRange, of: assetVideoTrack, at: .zero)
        }
        return compositionM
    }

    func createExportSession(beginTime: TimeInterval, endTime: TimeInterval) async throws -> AVAssetExportSession? {
        let compositionM = try await createComposition(beginTime: beginTime, endTime: endTime)
        guard !compositionM.tracks.isEmpty else { return nil }
        // An empty preset name makes AVAssetExportSession return nil, so every
        // export used to fail before it started.
        guard let exportSession = AVAssetExportSession(asset: compositionM, presetName: AVAssetExportPresetPassthrough) else {
            return nil
        }
        exportSession.shouldOptimizeForNetworkUse = true
        exportSession.outputFileType = .mp4
        return exportSession
    }

    func exportMp4(beginTime: TimeInterval, endTime: TimeInterval, outputURL: URL, progress: @escaping (Double) -> Void, completion: @escaping (Result<URL, Error>) -> Void) throws {
        // removeItem throws when the file does not exist, which made a fresh
        // export path fail before the export session was created.
        if FileManager.default.fileExists(atPath: outputURL.path) {
            try FileManager.default.removeItem(at: outputURL)
        }
        Task {
            let exportSession: AVAssetExportSession
            do {
                guard let session = try await createExportSession(beginTime: beginTime, endTime: endTime) else {
                    completion(.failure(NSError(domain: AVFoundationErrorDomain, code: -1, userInfo: [NSLocalizedDescriptionKey: "Cannot create an export session"])))
                    return
                }
                exportSession = session
            } catch {
                completion(.failure(error))
                return
            }
            exportSession.outputURL = outputURL
            await exportSession.export()
            switch exportSession.status {
            case .exporting:
                progress(Double(exportSession.progress))
            case .completed:
                progress(1)
                completion(.success(outputURL))
                exportSession.cancelExport()
            case .failed:
                if let error = exportSession.error {
                    completion(.failure(error))
                } else {
                    completion(.failure(NSError(domain: AVFoundationErrorDomain, code: -1, userInfo: [NSLocalizedDescriptionKey: "Export failed"])))
                }
                exportSession.cancelExport()
            case .cancelled:
                completion(.failure(NSError(domain: AVFoundationErrorDomain, code: -1, userInfo: [NSLocalizedDescriptionKey: "Export was cancelled"])))
                exportSession.cancelExport()
            case .unknown, .waiting:
                completion(.failure(NSError(domain: AVFoundationErrorDomain, code: -1, userInfo: [NSLocalizedDescriptionKey: "Export did not complete"])))
            @unknown default:
                completion(.failure(NSError(domain: AVFoundationErrorDomain, code: -1, userInfo: [NSLocalizedDescriptionKey: "Export did not complete"])))
            }
        }
    }

    func exportMp4(beginTime: TimeInterval, endTime: TimeInterval, progress: @escaping (Double) -> Void, completion: @escaping (Result<URL, Error>) -> Void) throws {
        guard let documentsURL = FileManager.default.urls(for: .documentDirectory, in: .userDomainMask).first else {
            completion(.failure(NSError(domain: NSCocoaErrorDomain, code: NSFileNoSuchFileError, userInfo: [NSLocalizedDescriptionKey: "Documents directory is unavailable"])))
            return
        }
        // `appendingPathExtension` turned `.../Documents` into
        // `.../Documents.Export.mp4`, next to the Documents folder.
        let exportURL = documentsURL.appendingPathComponent("Export.mp4")
        try exportMp4(beginTime: beginTime, endTime: endTime, outputURL: exportURL, progress: progress, completion: completion)
    }
}

extension UIImageView {
    func image(url: URL?) {
        guard let url else { return }
        DispatchQueue.global().async { [weak self] in
            guard let self else { return }
            let data = try? Data(contentsOf: url)
            let image = data.flatMap { UIImage(data: $0) }
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                self.image = image
            }
        }
    }
}

#if canImport(UIKit)
extension AVPlayer.HDRMode {
    var dynamicRange: DynamicRange {
        if contains(.dolbyVision) {
            return .dolbyVision
        } else if contains(.hlg) {
            return .hlg
        } else if contains(.hdr10) {
            return .hdr10
        } else {
            return .sdr
        }
    }
}
#endif

public extension FourCharCode {
    var string: String {
        let bytes: [UInt8] = [
            UInt8(truncatingIfNeeded: self >> 24),
            UInt8(truncatingIfNeeded: self >> 16),
            UInt8(truncatingIfNeeded: self >> 8),
            UInt8(truncatingIfNeeded: self),
        ]
        return String(decoding: bytes.prefix { $0 != 0 }, as: UTF8.self)
    }
}

extension CMTime {
    init(seconds: TimeInterval) {
        self.init(seconds: seconds, preferredTimescale: Int32(USEC_PER_SEC))
    }
}

extension CMTimeRange {
    init(start: TimeInterval, end: TimeInterval) {
        self.init(start: CMTime(seconds: start), end: CMTime(seconds: end))
    }
}

extension CGPoint {
    var reverse: CGPoint {
        CGPoint(x: y, y: x)
    }
}

extension CGSize {
    var reverse: CGSize {
        CGSize(width: height, height: width)
    }

    var toPoint: CGPoint {
        CGPoint(x: width, y: height)
    }

    var isHorizonal: Bool {
        width > height
    }
}

func * (left: CGSize, right: CGFloat) -> CGSize {
    CGSize(width: left.width * right, height: left.height * right)
}

func * (left: CGPoint, right: CGFloat) -> CGPoint {
    CGPoint(x: left.x * right, y: left.y * right)
}

func * (left: CGRect, right: CGFloat) -> CGRect {
    CGRect(origin: left.origin * right, size: left.size * right)
}

func - (left: CGSize, right: CGSize) -> CGSize {
    CGSize(width: left.width - right.width, height: left.height - right.height)
}

@inline(__always)
@preconcurrency
public func runOnMainThread(block: @escaping @MainActor () -> Void) {
    if Thread.isMainThread {
        MainActor.assumeIsolated { block() }
    } else {
        Task { @MainActor in block() }
    }
}

/// Orders source replacements and the `prepareToPlay` calls that depend on
/// them, no matter which thread submitted either. Commands are applied on the
/// main actor in submission order:
/// - a newer replacement discards an older queued replacement, so an off-main
///   `replace(B)` can never reopen after a main-thread `replace(C)`;
/// - a prepare submitted after a queued replacement runs only once the latest
///   replacement has been applied, so it never prepares the superseded asset
///   (and does not run early and leave the replacement unprepared);
/// - a newer prepare supersedes an older queued prepare.
final class ReplacementSequencer {
    private let lock = NSLock()
    private var submission: UInt64 = 0
    private var latestReplacement: UInt64 = 0
    private var appliedReplacement: UInt64 = 0
    private var latestPrepare: UInt64 = 0
    private var prepareTarget: UInt64 = 0
    private var appliedPrepare: UInt64 = 0
    private var latestCommand: UInt64 = 0

    func submitReplacement() -> UInt64 {
        lock.withLock {
            submission &+= 1
            latestReplacement = submission
            latestCommand = submission
            return submission
        }
    }

    /// A replacement submitted earlier than this one must not run.
    func shouldApplyReplacement(_ id: UInt64) -> Bool {
        lock.withLock { id == latestReplacement }
    }

    func submitPrepare() -> UInt64 {
        lock.withLock {
            submission &+= 1
            latestPrepare = submission
            prepareTarget = latestReplacement
            latestCommand = submission
            return submission
        }
    }

    /// Returns true when the caller may prepare now. Returns false when the
    /// prepare was superseded, already handled, or must wait for a replacement
    /// that has been submitted but not applied yet; `completeReplacement` runs
    /// it once that replacement lands.
    func beginPrepare(_ id: UInt64) -> Bool {
        lock.withLock {
            guard id == latestPrepare, id > appliedPrepare else { return false }
            guard prepareTarget <= appliedReplacement else { return false }
            appliedPrepare = id
            return true
        }
    }

    /// Whether no newer source command has retired this prepare since
    /// `beginPrepare` accepted it. Checked again on the main actor, where a
    /// worker shutdown can land between the reservation and its application.
    func isCurrentPrepare(_ id: UInt64) -> Bool {
        lock.withLock { id == latestPrepare }
    }

    /// Called on the main actor after a replacement is applied. Returns true
    /// when a prepare submitted behind it must now run.
    func completeReplacement(_ id: UInt64) -> Bool {
        lock.withLock {
            guard id == latestReplacement, id > appliedReplacement else { return false }
            appliedReplacement = id
            guard latestPrepare > appliedPrepare, prepareTarget <= id else { return false }
            appliedPrepare = latestPrepare
            return true
        }
    }

    /// Drops queued replacements and prepares that were submitted before a
    /// shutdown, so a replacement racing the shutdown cannot reopen it. A
    /// prepare submitted after the shutdown sees the retire watermark below
    /// it and runs against whatever asset the engine keeps.
    func cancelPendingCommands() {
        lock.withLock {
            submission &+= 1
            latestReplacement = submission
            appliedReplacement = submission
            latestPrepare = submission
            prepareTarget = submission
            appliedPrepare = submission
            latestCommand = submission
        }
    }

    /// Reserves a shutdown at call time. Every queued replacement and prepare
    /// submitted before it is retired; commands submitted afterwards get newer
    /// ids, so a worker source that races the reentrant shutdown wins.
    func submitShutdown() -> UInt64 {
        lock.withLock {
            submission &+= 1
            latestReplacement = submission
            appliedReplacement = submission
            latestPrepare = submission
            prepareTarget = submission
            appliedPrepare = submission
            latestCommand = submission
            return submission
        }
    }

    /// A shutdown must apply only when no newer source command was submitted,
    /// even if its application was deferred behind a mutation.
    func shouldApplyShutdown(_ id: UInt64) -> Bool {
        lock.withLock { id == latestCommand }
    }
}

/// Defers source commands (`replace`, `prepareToPlay`, `shutdown`) that a
/// delegate callback submits while a replacement is mutating the engine on
/// the main thread. Without the gate the outer replacement resumes after the
/// callback, tears down the reentrant asset and installs its own, leaving the
/// engine unready and the newest source lost. Deferred commands run in
/// submission order as soon as the active mutation finishes, so a reentrant
/// `replace(C)` + `prepareToPlay()` still leaves C installed, prepared and
/// ready.
final class SourceCommandGate {
    private let lock = NSLock()
    private var mutationDepth = 0
    private var draining = false
    private var deferred = [@MainActor () -> Void]()

    /// Whether a source mutation is currently in progress on the main thread.
    var isMutatingOnCurrentThread: Bool {
        guard Thread.isMainThread else { return false }
        return lock.withLock { mutationDepth > 0 }
    }

    /// Returns true when the command must stop now: it was queued behind the
    /// replacement currently mutating engine state on this thread. Commands
    /// from other threads keep their own ordering and are not deferred; their
    /// main-actor work already runs after the mutation.
    func deferIfMutating(_ command: @escaping @MainActor () -> Void) -> Bool {
        guard Thread.isMainThread else { return false }
        return lock.withLock {
            guard mutationDepth > 0 else { return false }
            deferred.append(command)
            return true
        }
    }

    /// Runs one source mutation and then drains every command that a delegate
    /// callback deferred while it ran. Draining happens only after the
    /// outermost mutation, so the deferred command sees the fully installed
    /// engine state instead of the half-torn-down one.
    @MainActor
    func performMutation(_ body: @MainActor () -> Void) {
        lock.withLock { mutationDepth += 1 }
        body()
        drainIfIdle()
    }

    @MainActor
    private func drainIfIdle() {
        let commands: [@MainActor () -> Void] = lock.withLock {
            mutationDepth -= 1
            guard mutationDepth == 0, !draining, !deferred.isEmpty else { return [] }
            draining = true
            let commands = deferred
            deferred.removeAll()
            return commands
        }
        guard !commands.isEmpty else { return }
        var queue = commands
        var index = 0
        while index < queue.count {
            queue[index]()
            index += 1
            let more: [@MainActor () -> Void] = lock.withLock {
                let commands = deferred
                deferred.removeAll()
                return commands
            }
            queue.append(contentsOf: more)
        }
        lock.withLock { draining = false }
    }
}

/// Orders playback controls by call time even when the main actor is busy.
final class PlaybackIntentSequence {
    struct Source: Equatable {
        fileprivate let media: UInt64
        fileprivate let lifecycle: UInt64
    }

    struct SeekRequest: Equatable {
        let id: UInt64
        let source: Source
    }

    private let lock = NSLock()
    private var submission: UInt64 = 0
    private var generation: UInt64 = 0
    private var latestSeek: SeekRequest?
    private var settledSeek: UInt64 = 0
    private var mediaGeneration: UInt64 = 0
    private var appliedMediaGeneration: UInt64 = 0
    private var appliedMediaURL: URL?
    private var mediaUpdateGeneration: UInt64 = 0
    private var appliedMediaUpdateGeneration: UInt64 = 0
    private var requestedState: MediaPlaybackState?
    private var lifecycleGeneration: UInt64 = 0
    private var pendingStop: UInt64?
    /// The `ReplacementSequencer` command that reserved `pendingStop`, when it
    /// was a shutdown. A prepare submitted before that command must not clear
    /// the newer stop intent while its own reservation is being rejected.
    private var pendingStopCommand: UInt64?
    private var pendingPlaylistCommands = 0
    private var standaloneMediaSubmission: UInt64 = 0

    init(initialMediaURL: URL? = nil) {
        appliedMediaURL = initialMediaURL
    }

    var current: UInt64 { lock.withLock { generation } }
    var isStopping: Bool { lock.withLock { pendingStop != nil } }

    private func advance(to state: MediaPlaybackState, invalidatesSourceOnSubmission: Bool) -> UInt64? {
        lock.withLock {
            if state == .paused, pendingStop != nil { return nil }
            submission &+= 1
            generation = submission
            requestedState = state
            if state == .stopped {
                if invalidatesSourceOnSubmission { lifecycleGeneration &+= 1 }
                pendingStop = generation
                pendingStopCommand = nil
            } else if state == .playing {
                pendingStop = nil
                pendingStopCommand = nil
            }
            return generation
        }
    }

    private var source: Source {
        Source(media: mediaGeneration, lifecycle: lifecycleGeneration)
    }

    var currentSeek: UInt64 {
        lock.withLock { latestSeek.flatMap { $0.source == source ? $0.id : nil } ?? 0 }
    }
    var pendingSeek: UInt64? { lock.withLock { pendingSeekLocked } }
    var currentSource: Source { lock.withLock { source } }

    func invalidateSourceCommands() {
        lock.withLock { lifecycleGeneration &+= 1 }
    }

    // EOF from the old source or from a timeline about to be sought must
    // leave the playlist alone, even before the main actor handles the seek.
    var canFinishMedia: Bool { lock.withLock { canFinishMediaLocked } }
    var canRecordEOF: Bool { lock.withLock { canRecordEOFLocked } }

    private var canRecordEOFLocked: Bool {
        appliedMediaGeneration == mediaGeneration && pendingStop == nil
    }

    // Read with lock held when claiming an EOF playlist advance, too.
    private var canFinishMediaLocked: Bool {
        canRecordEOFLocked && pendingSeekLocked == nil
    }

    private var pendingSeekLocked: UInt64? {
        guard let latestSeek, latestSeek.source == source, latestSeek.id != settledSeek else { return nil }
        return latestSeek.id
    }

    func submitSeek() -> SeekRequest {
        lock.withLock { recordSeek() }
    }

    private func recordSeek() -> SeekRequest {
        submission &+= 1
        let seek = SeekRequest(id: submission, source: source)
        latestSeek = seek
        return seek
    }

    func submitMediaSeek(_ action: @escaping @MainActor (SeekRequest) -> Void) {
        let apply = lock.withLock {
            let request = recordSeek()
            let followsPlaylist = pendingPlaylistCommands > 0
            let apply: @MainActor () -> Void = {
                let boundRequest = self.lock.withLock {
                    guard followsPlaylist, self.latestSeek == request,
                          self.lifecycleGeneration == request.source.lifecycle,
                          self.standaloneMediaSubmission < request.id else { return request }
                    let bound = SeekRequest(id: request.id, source: self.source)
                    self.latestSeek = bound
                    return bound
                }
                action(boundRequest)
            }
            return enqueueAfterMediaUpdates(apply)
        }
        if let apply { runOnMainThread(block: apply) }
    }

    func isCurrent(_ seek: SeekRequest, includingDuringPendingStop: Bool = false) -> Bool {
        lock.withLock { latestSeek == seek && source == seek.source && (includingDuringPendingStop || pendingStop == nil) }
    }

    func settleSeek(_ seek: UInt64) {
        lock.withLock {
            if latestSeek?.id == seek { settledSeek = seek }
        }
    }

    // Call with the submission lock held to enqueue behind existing edits.
    private func enqueueAfterMediaUpdates(_ action: @escaping @MainActor () -> Void) -> (@MainActor () -> Void)? {
        if pendingPlaylistCommands > 0 || appliedMediaUpdateGeneration != mediaUpdateGeneration {
            DispatchQueue.main.async { action() }
            return nil
        }
        return action
    }

    // A valid seek claims playback intent only if no newer control has
    // arrived. Its target has independent ordering against other seeks.
    func applySeek(_ seek: UInt64, autoPlay: Bool) -> UInt64? {
        lock.withLock {
            guard latestSeek?.id == seek, latestSeek?.source == source, generation < seek, pendingStop == nil else { return nil }
            generation = seek
            requestedState = autoPlay ? .playing : .paused
            return seek
        }
    }

    func isCurrent(_ intent: UInt64) -> Bool {
        lock.withLock { generation == intent }
    }

    func pendingState(after appliedIntent: UInt64) -> MediaPlaybackState? {
        lock.withLock { generation == appliedIntent ? nil : requestedState }
    }

    func afterMediaUpdates(_ action: @escaping @MainActor () -> Void) {
        runOnMainThread {
            if self.lock.withLock({ self.appliedMediaUpdateGeneration != self.mediaUpdateGeneration || self.pendingPlaylistCommands > 0 }) {
                DispatchQueue.main.async { self.afterMediaUpdates(action) }
            } else {
                action()
            }
        }
    }

    struct PlaylistCommand {
        fileprivate let lifecycle: UInt64
        fileprivate let submission: UInt64
    }

    func submitPlaylistCommand(navigating: Bool = false, _ action: @escaping @MainActor (PlaylistCommand) -> Void) {
        let inline: (@MainActor () -> Void)? = lock.withLock {
            submission &+= 1
            let command = PlaylistCommand(lifecycle: lifecycleGeneration, submission: submission)
            pendingPlaylistCommands += 1
            let apply: @MainActor () -> Void = {
                defer { self.lock.withLock { self.pendingPlaylistCommands -= 1 } }
                action(command)
            }
            // An idle main-thread edit remains synchronous. A reentrant edit
            // or an edit behind queued navigation joins the same FIFO.
            if !navigating, Thread.isMainThread, pendingPlaylistCommands == 1 { return apply }
            DispatchQueue.main.async { apply() }
            return nil
        }
        if let inline { MainActor.assumeIsolated { inline() } }
    }

    func playlistAutoplay(for command: PlaylistCommand) -> Bool {
        lock.withLock {
            guard generation > command.submission else { return true }
            return requestedState == .playing
        }
    }

    func submit(_ state: MediaPlaybackState, invalidatesSourceOnSubmission: Bool = true,
                _ action: @escaping @MainActor (UInt64) -> Void) {
        guard let intent = advance(to: state, invalidatesSourceOnSubmission: invalidatesSourceOnSubmission) else { return }
        runOnMainThread {
            guard self.lock.withLock({
                guard self.generation == intent else { return false }
                if state == .stopped, !invalidatesSourceOnSubmission { self.lifecycleGeneration &+= 1 }
                return true
            }) else { return }
            defer {
                if state == .stopped {
                    self.lock.withLock {
                        if self.pendingStop == intent {
                            self.pendingStop = nil
                            self.pendingStopCommand = nil
                        }
                    }
                }
            }
            action(intent)
        }
    }

    // A prepare or replacement can supersede a queued stop while preserving
    // a queued pause. Pause does not order changes to the media lifecycle.
    // `afterSequence` is the caller's `ReplacementSequencer` command id: a
    // pending shutdown reserved by a newer command must keep its stop intent.
    func submitRestart(resetsPlaybackIntent: Bool = false, bindsMedia: Bool = false,
                       afterSequence command: UInt64? = nil,
                       _ action: @escaping @MainActor (UInt64?) -> Void) {
        let apply: (@MainActor () -> Void)? = lock.withLock {
            guard beginRestart(resetsPlaybackIntent: resetsPlaybackIntent, afterSequence: command) else {
                return nil
            }
            let source = self.source
            let replacementIntent = requestedState == nil ? generation : nil
            let followsPlaylist = pendingPlaylistCommands > 0
            let standaloneSubmission = standaloneMediaSubmission
            let apply: @MainActor () -> Void = {
                guard self.lock.withLock({
                    guard self.lifecycleGeneration == source.lifecycle else { return false }
                    return !bindsMedia || self.mediaGeneration == source.media
                        || (followsPlaylist && self.standaloneMediaSubmission == standaloneSubmission)
                }) else { return }
                action(replacementIntent)
            }
            return bindsMedia ? enqueueAfterMediaUpdates(apply) : apply
        }
        if let apply { runOnMainThread(block: apply) }
    }

    /// The replacement id and the restart lifecycle token a `replace` call
    /// reserved together. See `reserveReplacement`.
    struct ReplacementReservation: Sendable {
        let replacement: UInt64
        fileprivate let lifecycle: UInt64
        fileprivate let intent: UInt64?
    }

    /// Assigns a replacement id and advances the restart lifecycle in one
    /// synchronized step. Two replacements racing on different threads can no
    /// longer interleave their id reservation and their restart submission: the
    /// newer replacement always holds the newer lifecycle token, so an older
    /// replacement that submits its restart later can never invalidate the
    /// newer one's restart (nor be mistaken for the winner).
    func reserveReplacement(_ sequencer: ReplacementSequencer) -> ReplacementReservation {
        lock.withLock {
            beginRestart(resetsPlaybackIntent: true)
            let replacement = sequencer.submitReplacement()
            return ReplacementReservation(
                replacement: replacement,
                lifecycle: lifecycleGeneration,
                intent: requestedState == nil ? generation : nil
            )
        }
    }

    /// Runs a reserved replacement on the main actor unless a newer restart
    /// superseded its lifecycle after it was reserved. The replacement id
    /// still decides between two restarts that shared no lifecycle change.
    func submitReplacement(_ reservation: ReplacementReservation,
                           _ action: @escaping @MainActor (UInt64?) -> Void) {
        runOnMainThread {
            guard self.lock.withLock({ self.lifecycleGeneration == reservation.lifecycle }) else { return }
            action(reservation.intent)
        }
    }

    /// The shutdown id and playback intent a `shutdown` call reserved
    /// together. See `reserveShutdown`.
    struct ShutdownReservation: Sendable {
        let shutdown: UInt64
        let intent: UInt64
    }

    /// Reserves a shutdown and its `.stopped` intent in one synchronized step,
    /// before the source-command gate decides whether the application must be
    /// deferred. A reentrant shutdown that arrived while a replacement was
    /// mutating therefore keeps its call-time place: a worker replacement or
    /// prepare submitted afterwards holds a newer command id and a newer
    /// playback intent, so the older shutdown's deferred application no-ops.
    func reserveShutdown(_ sequencer: ReplacementSequencer) -> ShutdownReservation {
        lock.withLock {
            let shutdown = sequencer.submitShutdown()
            submission &+= 1
            generation = submission
            requestedState = .stopped
            pendingStop = generation
            pendingStopCommand = shutdown
            return ShutdownReservation(shutdown: shutdown, intent: generation)
        }
    }

    /// Applies a reserved shutdown on the main actor unless a newer source
    /// command or playback control superseded it. Only the application is
    /// deferred; the ordering was fixed by `reserveShutdown`.
    func submitShutdown(_ reservation: ShutdownReservation,
                        _ sequencer: ReplacementSequencer,
                        _ action: @escaping @MainActor () -> Void) {
        runOnMainThread {
            let shouldApply = self.lock.withLock { () -> Bool in
                guard self.generation == reservation.intent,
                      sequencer.shouldApplyShutdown(reservation.shutdown) else { return false }
                // Applying the stop retires source commands reserved before
                // it, exactly like a non-invalidating `.stopped` submission.
                self.lifecycleGeneration &+= 1
                return true
            }
            guard shouldApply else { return }
            defer {
                self.lock.withLock {
                    if self.pendingStop == reservation.intent {
                        self.pendingStop = nil
                        self.pendingStopCommand = nil
                    }
                }
            }
            action()
        }
    }

    func submitMediaUpdate(url: URL?, finishing finishedSource: Source? = nil, navigation: PlaylistCommand? = nil,
                           playlistEdit: PlaylistCommand? = nil,
                           _ action: @escaping @MainActor (UInt64?) -> Void) {
        let apply: (@MainActor () -> Void)? = lock.withLock {
            if let navigation,
               navigation.lifecycle != lifecycleGeneration || pendingStop != nil
               || appliedMediaUpdateGeneration != mediaUpdateGeneration
            { return nil }
            if let playlistEdit, standaloneMediaSubmission > playlistEdit.submission { return nil }
            if let finishedSource,
               finishedSource != source || !canFinishMediaLocked || appliedMediaUpdateGeneration != mediaUpdateGeneration
            { return nil }
            if playlistEdit == nil, navigation == nil, finishedSource == nil {
                submission &+= 1
                standaloneMediaSubmission = submission
            }
            // A list-only update still supersedes any older queued URL
            // update. Seeks on the retained item keep their media identity.
            mediaUpdateGeneration &+= 1
            let update = mediaUpdateGeneration
            if let url, url != appliedMediaURL {
                mediaGeneration = update
            } else {
                mediaGeneration = appliedMediaGeneration
            }
            let restarts = mediaGeneration != appliedMediaGeneration
            let source = Source(media: mediaGeneration, lifecycle: playlistEdit?.lifecycle ?? lifecycleGeneration)
            if restarts, source.lifecycle == lifecycleGeneration { beginRestart(resetsPlaybackIntent: false) }
            let replacementIntent: UInt64?
            if let navigation, generation < navigation.submission {
                generation = navigation.submission
                requestedState = .playing
                replacementIntent = generation
            } else {
                replacementIntent = requestedState == nil ? generation : nil
            }
            let apply: @MainActor () -> Void = {
                defer {
                    self.lock.withLock {
                        if self.mediaUpdateGeneration == update { self.appliedMediaUpdateGeneration = update }
                    }
                }
                guard self.lock.withLock({
                    guard self.mediaUpdateGeneration == update else { return false }
                    guard !restarts || self.lifecycleGeneration == source.lifecycle else {
                        self.mediaGeneration = self.appliedMediaGeneration
                        return false
                    }
                    if let url { self.appliedMediaURL = url }
                    self.appliedMediaGeneration = source.media
                    return true
                }) else { return }
                action(replacementIntent)
            }
            if Thread.isMainThread { return apply }
            DispatchQueue.main.async { apply() }
            return nil
        }
        if let apply { MainActor.assumeIsolated { apply() } }
    }

    // Called with lock held. Returns false when the restart is older than a
    // pending shutdown reserved through `ReplacementSequencer`; applying it
    // would clear the newer stop intent before its own reservation is
    // rejected, suppressing the shutdown.
    @discardableResult
    private func beginRestart(resetsPlaybackIntent: Bool, afterSequence command: UInt64? = nil) -> Bool {
        if let command, let stopCommand = pendingStopCommand, stopCommand > command {
            return false
        }
        if resetsPlaybackIntent { lifecycleGeneration &+= 1 }
        if resetsPlaybackIntent || pendingStop != nil {
            submission &+= 1
            generation = submission
            pendingStop = nil
            pendingStopCommand = nil
            requestedState = nil
        }
        return true
    }
}

public extension URL {
    var isMovie: Bool {
        if let typeID = try? resourceValues(forKeys: [.typeIdentifierKey]).typeIdentifier {
            return UTType(typeID)?.conforms(to: .movie) == true
        }
        return false
    }

    var isAudio: Bool {
        if let typeID = try? resourceValues(forKeys: [.typeIdentifierKey]).typeIdentifier {
            return UTType(typeID)?.conforms(to: .audio) == true
        }
        return false
    }

    var isSubtitle: Bool {
        ["ass", "srt", "ssa", "vtt"].contains(pathExtension.lowercased())
    }

    var isPlaylist: Bool {
        ["cue", "m3u", "pls"].contains(pathExtension.lowercased())
    }

    func parsePlaylist() async throws -> [(String, URL, [String: String])] {
        let data = try await data()
        var entrys = data.parsePlaylist()
        for i in 0 ..< entrys.count {
            var entry = entrys[i]
            if entry.1.path.hasPrefix("./") {
                entry.1 = deletingLastPathComponent().appendingPathComponent(entry.1.path).standardized
                entrys[i] = entry
            }
        }
        return entrys
    }

    func data(userAgent: String? = nil) async throws -> Data {
        if isFileURL {
            return try Data(contentsOf: self)
        } else {
            var request = URLRequest(url: self)
            if let userAgent {
                request.addValue(userAgent, forHTTPHeaderField: "User-Agent")
            }
            let (data, _) = try await URLSession.shared.data(for: request)
            return data
        }
    }

    func download(userAgent: String? = nil, completion: @escaping ((String, URL) -> Void)) {
        var request = URLRequest(url: self)
        if let userAgent {
            request.addValue(userAgent, forHTTPHeaderField: "User-Agent")
        }
        let task = URLSession.shared.downloadTask(with: request) { url, response, _ in
            guard let url, let response else {
                return
            }
            // 下载的临时文件要马上就用。不然可能会马上被清空
            completion(response.suggestedFilename ?? url.lastPathComponent, url)
        }
        task.resume()
    }
}

public extension Data {
    func parsePlaylist() -> [(String, URL, [String: String])] {
        guard let string = String(data: self, encoding: .utf8) else {
            return []
        }
        let scanner = Scanner(string: string)
        var entrys = [(String, URL, [String: String])]()
        guard let symbol = scanner.scanUpToCharacters(from: .newlines),
              symbol.range(of: "#EXTM3U", options: .caseInsensitive) != nil else {
            return []
        }
        while !scanner.isAtEnd {
            if let entry = scanner.parseM3U() {
                entrys.append(entry)
            }
        }
        return entrys
    }

    func md5() -> String {
        let digestData = Insecure.MD5.hash(data: self)
        return String(digestData.map { String(format: "%02hhx", $0) }.joined().prefix(32))
    }
}

extension Scanner {
    /*
     #EXTINF:-1 tvg-id="ExampleTV.ua" tvg-logo="https://image.com" group-title="test test", Example TV (720p) [Not 24/7]
     #EXTVLCOPT:http-referrer=http://example.com/
     #EXTVLCOPT:http-user-agent=Mozilla/5.0 (Windows NT 10.0; Win64; x64)
     http://example.com/stream.m3u8
     */
    func parseM3U() -> (String, URL, [String: String])? {
        if scanString("#EXTINF:") == nil {
            _ = scanUpToCharacters(from: .newlines)
            return nil
        }
        // Metadata belongs to this line. A malformed entry must leave the next
        // #EXTINF available to the playlist scanner.
        let line = string[currentIndex...].prefix(while: { !$0.isNewline })
        currentIndex = line.endIndex
        if !isAtEnd, string[currentIndex].isNewline {
            currentIndex = string.index(after: currentIndex)
        }
        let metadata = Scanner(string: String(line))
        var extinf = [String: String]()
        if let duration = metadata.scanDouble() {
            extinf["duration"] = String(duration)
        }
        var hasTitleSeparator = false
        while !metadata.isAtEnd {
            let start = metadata.currentIndex
            if metadata.scanString(",") != nil {
                hasTitleSeparator = true
                break
            }
            let key = metadata.scanUpToString("=")
            _ = metadata.scanString("=\"")
            let value = metadata.scanUpToString("\"")
            _ = metadata.scanString("\"")
            if let key, let value {
                extinf[key] = value
            }
            guard metadata.currentIndex > start else { break }
        }
        guard hasTitleSeparator else { return nil }
        let title = metadata.scanUpToCharacters(from: .newlines)
        // Consume this entry's blanks, comments, and directives line by line
        // until the URL line or the next #EXTINF. Stopping before #EXTINF leaves
        // a URL-less entry from swallowing the next entry.
        while !isAtEnd {
            let rawLine = string[currentIndex...].prefix(while: { !$0.isNewline })
            let trimmed = rawLine.trimmingCharacters(in: .whitespaces)
            if trimmed.droppingCaseInsensitivePrefix("#EXTINF:") != nil {
                return nil
            }
            currentIndex = rawLine.endIndex
            if !isAtEnd, string[currentIndex].isNewline {
                currentIndex = string.index(after: currentIndex)
            }
            if trimmed.isEmpty {
                continue
            }
            if let contents = trimmed.droppingCaseInsensitivePrefix("#EXT") {
                if let body = contents.droppingCaseInsensitivePrefix("VLCOPT:") {
                    if let equals = body.firstIndex(of: "=") {
                        let key = String(body[..<equals])
                        let value = String(body[body.index(after: equals)...])
                        extinf[key] = value
                    }
                } else if let colon = contents.firstIndex(of: ":") {
                    let key = String(contents[..<colon])
                    let value = String(contents[contents.index(after: colon)...])
                    extinf[key] = value
                }
                continue
            }
            if let body = trimmed.droppingCaseInsensitivePrefix("#KODIPROP:") {
                if let equals = body.firstIndex(of: "=") {
                    let key = String(body[..<equals])
                    let value = String(body[body.index(after: equals)...])
                    extinf[key] = value
                }
                continue
            }
            if trimmed.hasPrefix("#") {
                continue
            }
            guard let url = URL(string: trimmed) else { return nil }
            return (title ?? url.lastPathComponent, url, extinf)
        }
        return nil
    }
}

private extension StringProtocol {
    func droppingCaseInsensitivePrefix(_ prefix: String) -> SubSequence? {
        guard let range = range(of: prefix, options: [.caseInsensitive, .anchored]) else {
            return nil
        }
        return self[range.upperBound...]
    }
}

extension HTTPURLResponse {
    var filename: String? {
        let httpFileName = "attachment; filename="
        if var disposition = value(forHTTPHeaderField: "Content-Disposition"), disposition.hasPrefix(httpFileName) {
            disposition.removeFirst(httpFileName.count)
            return disposition
        }
        return nil
    }
}

public extension Double {
    var kmFormatted: String {
        //        return .formatted(.number.notation(.compactName))
        if self >= 1_000_000 {
            return String(format: "%.1fM", locale: Locale.current, self / 1_000_000)
            //                .replacingOccurrences(of: ".0", with: "")
        } else if self >= 10000, self <= 999_999 {
            return String(format: "%.1fK", locale: Locale.current, self / 1000)
            //                .replacingOccurrences(of: ".0", with: "")
        } else {
            return String(format: "%.0f", locale: Locale.current, self)
        }
    }
}

extension TextAlignment: @retroactive RawRepresentable {
    public typealias RawValue = String
    public init?(rawValue: RawValue) {
        if rawValue == "Leading" {
            self = .leading
        } else if rawValue == "Center" {
            self = .center
        } else if rawValue == "Trailing" {
            self = .trailing
        } else {
            return nil
        }
    }

    public var rawValue: RawValue {
        switch self {
        case .leading:
            return "Leading"
        case .center:
            return "Center"
        case .trailing:
            return "Trailing"
        }
    }
}

extension TextAlignment: @retroactive Identifiable {
    public var id: Self { self }
}

extension HorizontalAlignment: @retroactive Hashable, @retroactive RawRepresentable {
    public typealias RawValue = String
    public init?(rawValue: RawValue) {
        if rawValue == "Leading" {
            self = .leading
        } else if rawValue == "Center" {
            self = .center
        } else if rawValue == "Trailing" {
            self = .trailing
        } else {
            return nil
        }
    }

    public var rawValue: RawValue {
        switch self {
        case .leading:
            return "Leading"
        case .center:
            return "Center"
        case .trailing:
            return "Trailing"
        default:
            return ""
        }
    }
}

extension HorizontalAlignment: @retroactive Identifiable {
    public var id: Self { self }
}

extension VerticalAlignment: @retroactive Hashable, @retroactive RawRepresentable {
    public typealias RawValue = String
    public init?(rawValue: RawValue) {
        if rawValue == "Top" {
            self = .top
        } else if rawValue == "Center" {
            self = .center
        } else if rawValue == "Bottom" {
            self = .bottom
        } else {
            return nil
        }
    }

    public var rawValue: RawValue {
        switch self {
        case .top:
            return "Top"
        case .center:
            return "Center"
        case .bottom:
            return "Bottom"
        default:
            return ""
        }
    }
}

extension VerticalAlignment: @retroactive Identifiable {
    public var id: Self { self }
}

extension Color: @retroactive RawRepresentable {
    public typealias RawValue = String
    public init?(rawValue: RawValue) {
        guard let data = Data(base64Encoded: rawValue) else {
            self = .black
            return
        }

        do {
            let color = try NSKeyedUnarchiver.unarchivedObject(ofClass: UIColor.self, from: data) ?? .black
            self = Color(color)
        } catch {
            self = .black
        }
    }

    public var rawValue: RawValue {
        do {
            if #available(macOS 11.0, iOS 14, tvOS 14, *) {
                let data = try NSKeyedArchiver.archivedData(withRootObject: UIColor(self), requiringSecureCoding: false) as Data
                return data.base64EncodedString()
            } else {
                return ""
            }
        } catch {
            return ""
        }
    }
}

extension Array: @retroactive RawRepresentable where Element: Codable {
    public init?(rawValue: String) {
        guard let data = rawValue.data(using: .utf8),
              let result = try? JSONDecoder().decode([Element].self, from: data)
        else { return nil }
        self = result
    }

    public var rawValue: String {
        guard let data = try? JSONEncoder().encode(self),
              let result = String(data: data, encoding: .utf8)
        else {
            return "[]"
        }
        return result
    }
}

extension Date: @retroactive RawRepresentable {
    public typealias RawValue = String
    public init?(rawValue: RawValue) {
        guard let data = rawValue.data(using: .utf8),
              let date = try? JSONDecoder().decode(Date.self, from: data)
        else {
            return nil
        }
        self = date
    }

    public var rawValue: RawValue {
        guard let data = try? JSONEncoder().encode(self),
              let result = String(data: data, encoding: .utf8)
        else {
            return ""
        }
        return result
    }
}

extension CGImage {
    /// Upper bound for the composited image. Subtitle/overlay rects come from a
    /// container or a bitmap cue, so an absurd one used to size the CGContext.
    static let maxCombineDimension = 8192

    static func combine(images: [(CGRect, CGImage)]) -> CGImage? {
        if images.isEmpty {
            return nil
        }
        if images.count == 1 {
            return images[0].1
        }
        var width = 0
        var height = 0
        for (rect, _) in images {
            // CGRect can hold non-finite coordinates; `Int(rect.maxX)` traps on
            // them (SIGTRAP: 2^63 is out of range). Reject the whole composite
            // rather than silently cropping a cue to nothing.
            guard rect.origin.x.isFinite, rect.origin.y.isFinite,
                  rect.maxX.isFinite, rect.maxY.isFinite,
                  rect.width.isFinite, rect.height.isFinite
            else { return nil }
            let maxX = rect.maxX.rounded(.up)
            let maxY = rect.maxY.rounded(.up)
            guard maxX > 0, maxY > 0,
                  maxX <= CGFloat(maxCombineDimension), maxY <= CGFloat(maxCombineDimension)
            else { return nil }
            width = max(width, Int(maxX))
            height = max(height, Int(maxY))
        }
        guard width > 0, height > 0,
              width <= maxCombineDimension, height <= maxCombineDimension
        else { return nil }
        let bitsPerComponent = 8
        // `bytesPerRow: 0` lets Core Graphics pick the minimum aligned stride.
        // The old `4 * 8 * 8 * width` asked for 256 bytes per row, i.e. 64x the
        // framebuffer (530 MB-2.1 GB for a 1080p/4K subtitle canvas).
        return autoreleasepool {
            let context = CGContext(data: nil, width: width, height: height, bitsPerComponent: bitsPerComponent, bytesPerRow: 0, space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
            guard let context else {
                return nil
            }
            //            context.clear(CGRect(origin: .zero, size: CGSize(width: width, height: height)))
            for (rect, cgImage) in images {
                context.draw(cgImage, in: CGRect(x: rect.origin.x, y: CGFloat(height) - rect.maxY, width: rect.width, height: rect.height))
            }
            let cgImage = context.makeImage()
            return cgImage
        }
    }

    func data(type: AVFileType, quality: CGFloat) -> Data? {
        autoreleasepool {
            guard let mutableData = CFDataCreateMutable(nil, 0),
                  let destination = CGImageDestinationCreateWithData(mutableData, type.rawValue as CFString, 1, nil)
            else {
                return nil
            }
            CGImageDestinationAddImage(destination, self, [kCGImageDestinationLossyCompressionQuality: quality] as CFDictionary)
            guard CGImageDestinationFinalize(destination) else {
                return nil
            }
            return mutableData as Data
        }
    }

    static func make(rgbData: UnsafePointer<UInt8>, linesize: Int, width: Int, height: Int, isAlpha: Bool = false) -> CGImage? {
        guard width > 0, height > 0 else { return nil }
        let bytesPerPixel = isAlpha ? 4 : 3
        let (minRowBytes, rowOverflow) = width.multipliedReportingOverflow(by: bytesPerPixel)
        guard !rowOverflow, linesize >= minRowBytes else { return nil }
        let (dataLength, dataOverflow) = linesize.multipliedReportingOverflow(by: height)
        guard !dataOverflow,
              let data = CFDataCreate(kCFAllocatorDefault, rgbData, dataLength),
              let provider = CGDataProvider(data: data) else { return nil }
        let colorSpace = CGColorSpaceCreateDeviceRGB()
        let alphaInfo: CGImageAlphaInfo = isAlpha ? .last : .none
        let bitmapInfo = CGBitmapInfo(rawValue: alphaInfo.rawValue)
        // swiftlint:disable line_length
        return CGImage(width: width, height: height, bitsPerComponent: 8, bitsPerPixel: bytesPerPixel * 8, bytesPerRow: linesize, space: colorSpace, bitmapInfo: bitmapInfo, provider: provider, decode: nil, shouldInterpolate: false, intent: .defaultIntent)
        // swiftlint:enable line_length
    }
}

public extension AVFileType {
    static let png = AVFileType(UTType.png.identifier)
    static let jpeg2000 = AVFileType("public.jpeg-2000")
}

extension URL: @retroactive Identifiable {
    public var id: Self { self }
}

extension String: @retroactive Identifiable {
    public var id: Self { self }
}

extension Float: @retroactive Identifiable {
    public var id: Self { self }
}

public enum Either<Left, Right> {
    case left(Left), right(Right)
}

public extension Either {
    init(_ left: Left, or _: Right.Type) { self = .left(left) }
    init(_ left: Left) { self = .left(left) }
    init(_ right: Right) { self = .right(right) }
}

/// Allows to "box" another value.
final class Box<T> {
    let value: T

    init(_ value: T) {
        self.value = value
    }
}

extension Array {
    init(tuple: (Element, Element, Element, Element, Element, Element, Element, Element)) {
        self.init([tuple.0, tuple.1, tuple.2, tuple.3, tuple.4, tuple.5, tuple.6, tuple.7])
    }

    init(tuple: (Element, Element, Element, Element)) {
        self.init([tuple.0, tuple.1, tuple.2, tuple.3])
    }

    var tuple8: (Element, Element, Element, Element, Element, Element, Element, Element) {
        (self[0], self[1], self[2], self[3], self[4], self[5], self[6], self[7])
    }

    var tuple4: (Element, Element, Element, Element) {
        (self[0], self[1], self[2], self[3])
    }

    // 归并排序才是稳定排序。系统默认是快排
    func mergeSortBottomUp(isOrderedBefore: (Element, Element) -> Bool) -> [Element] {
        let n = count
        var z = [self, self] // the two working arrays
        var d = 0 // z[d] is used for reading, z[1 - d] for writing
        var width = 1
        while width < n {
            var i = 0
            while i < n {
                var j = i
                var l = i
                var r = i + width

                let lmax = Swift.min(l + width, n)
                let rmax = Swift.min(r + width, n)

                while l < lmax, r < rmax {
                    if isOrderedBefore(z[d][l], z[d][r]) {
                        z[1 - d][j] = z[d][l]
                        l += 1
                    } else {
                        z[1 - d][j] = z[d][r]
                        r += 1
                    }
                    j += 1
                }
                while l < lmax {
                    z[1 - d][j] = z[d][l]
                    j += 1
                    l += 1
                }
                while r < rmax {
                    z[1 - d][j] = z[d][r]
                    j += 1
                    r += 1
                }

                i += width * 2
            }

            width *= 2 // in each step, the subarray to merge becomes larger
            d = 1 - d // swap active array
        }
        return z[d]
    }
}
