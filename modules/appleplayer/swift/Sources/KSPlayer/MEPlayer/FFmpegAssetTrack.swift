//
//  FFmpegAssetTrack.swift
//  KSPlayer
//
//  Created by kintan on 2023/2/12.
//

import AVFoundation
import FFmpegKit
import Libavformat

/// Shares a single logical in-band CEA-608 closed-caption track across every
/// video variant of an `MEPlayerItem`. Adaptive or manual video switches keep
/// the same logical caption track ID, selection state, and overlay binding
/// without dropping captions until the user re-selects a new entry.
final class ClosedCaptionsRegistry {
    private let lock = NSLock()
    private var _track: FFmpegAssetTrack?
    private var _lastSourceVideoTrackID: Int32?
    private var _minimumTimelineEpoch: UInt64 = 0

    var track: FFmpegAssetTrack? {
        lock.withLock { _track }
    }

    func setMinimumTimelineEpoch(_ epoch: UInt64) {
        lock.withLock {
            if epoch > _minimumTimelineEpoch {
                _minimumTimelineEpoch = epoch
            }
        }
    }

    func ensureTrack(for videoTrack: FFmpegAssetTrack, options: KSOptions) -> FFmpegAssetTrack? {
        lock.lock()
        defer { lock.unlock() }
        guard !videoTrack.isDetached else { return nil }
        if let existing = _track, !existing.isDetached {
            return existing
        }
        guard let created = FFmpegAssetTrack(
            closedCaptionsFor: videoTrack,
            options: options,
            sharedTrackID: FFmpegAssetTrack.closedCaptionsTrackIDBase
        ) else {
            return nil
        }
        if _minimumTimelineEpoch > 0 {
            created.subtitle?.setMinimumTimelineEpoch(_minimumTimelineEpoch)
        }
        _track = created
        return created
    }

    /// Records the video stream feeding in-band captions and returns true when
    /// the caption source switched from a different video variant.
    func noteSourceVideoTrackID(_ videoTrackID: Int32) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        let switched = _lastSourceVideoTrackID.map { $0 != videoTrackID } ?? false
        _lastSourceVideoTrackID = videoTrackID
        return switched
    }

    func reset() {
        let old: FFmpegAssetTrack? = lock.withLock {
            let track = _track
            _track = nil
            _lastSourceVideoTrackID = nil
            return track
        }
        old?.detachStream()
        old?.subtitle?.shutdown()
    }
}

public class FFmpegAssetTrack: MediaPlayerTrack {
    /// Synthetic track ID base for in-band CEA-608 closed-caption tracks derived
    /// from video streams. Offset far above container stream indices so closed
    /// captions never collide with demuxed stream 0 and remain strictly positive
    /// (negative IDs mean "subtitles off" in the Appleplayer bridge).
    static let closedCaptionsTrackIDBase: Int32 = 1_000_000

    static func closedCaptionsTrackID(forVideoTrackID videoTrackID: Int32) -> Int32 {
        let normalized = max(0, videoTrackID)
        let (id, overflow) = closedCaptionsTrackIDBase.addingReportingOverflow(normalized)
        return overflow ? .max : id
    }

    public internal(set) var trackID: Int32 = 0
    public let codecName: String
    public var name: String = ""
    public private(set) var languageCode: String?
    public var nominalFrameRate: Float = 0
    var sourceFrameRate: Float?
    /// hasMeasuredFrameRate is false when the container has no usable frame rate.
    /// nominalFrameRate then carries the 24 fps pacing
    /// guess the decoder needs, but telemetry reports 0 so the app can keep
    /// the ffprobe rate instead of showing a fabricated 24 fps.
    public private(set) var hasMeasuredFrameRate = false
    public private(set) var avgFrameRate = Timebase.defaultValue
    public private(set) var realFrameRate = Timebase.defaultValue
    public private(set) var bitRate: Int64 = 0
    public let mediaType: AVFoundation.AVMediaType
    private(set) var isAttachedPicture = false
    public let formatName: String?
    public let bitDepth: Int32
    /// Guards `_stream`. `AVStream` pointers belong to the `AVFormatContext`,
    /// which the demux thread closes; without this lock a main-thread
    /// `isEnabled` read dereferenced a freed `AVStream` after shutdown.
    private let streamLock = NSLock()
    private var _stream: UnsafeMutablePointer<AVStream>?
    private var _isDetached = false
    private var streamEnabled = false
    private var selectionChanged: (() -> Void)?

    var isDetached: Bool { streamLock.withLock { _isDetached } }

    /// Forgets the `AVStream` before its `AVFormatContext` is freed. Called on
    /// the close thread for every asset track, so no later `isEnabled` access
    /// can touch freed memory.
    func detachStream() {
        streamLock.withLock {
            _stream = nil
            _isDetached = true
            streamEnabled = false
        }
    }

    // The demux thread applies the requested selection between FFmpeg calls.
    func applyStreamSelection() {
        streamLock.withLock {
            _stream?.pointee.discard = streamEnabled ? AVDISCARD_DEFAULT : AVDISCARD_ALL
        }
    }
    // Playback clock origin, inherited by generated closed-caption tracks.
    var startTime = CMTime.zero
    private let ownedCodecParameters: UnsafeMutablePointer<AVCodecParameters>
    var codecpar: UnsafePointer<AVCodecParameters> { UnsafePointer(ownedCodecParameters) }
    var timebase: Timebase = .defaultValue
    let bitsPerRawSample: Int32
    // audio
    public let audioDescriptor: AudioDescriptor?
    // subtitle
    public let isImageSubtitle: Bool
    public var delay: TimeInterval = 0
    var subtitle: SyncPlayerItemTrack<SubtitleFrame>?
    // video
    public private(set) var rotation: Int16 = 0
    public var dovi: DOVIDecoderConfigurationRecord?
    public let fieldOrder: FFmpegFieldOrder
    public let formatDescription: CMFormatDescription?
    private var _closedCaptionsTrack: FFmpegAssetTrack?
    private var _closedCaptionsRegistry: ClosedCaptionsRegistry?
    var closedCaptionsRegistry: ClosedCaptionsRegistry? {
        get { streamLock.withLock { _closedCaptionsRegistry } }
        set { streamLock.withLock { _closedCaptionsRegistry = newValue } }
    }
    var closedCaptionsTrack: FFmpegAssetTrack? {
        get {
            let (registry, local) = streamLock.withLock { (_closedCaptionsRegistry, _closedCaptionsTrack) }
            return registry?.track ?? local
        }
        set { streamLock.withLock { _closedCaptionsTrack = newValue } }
    }

    func ensureClosedCaptionsTrack(options: KSOptions) -> FFmpegAssetTrack? {
        if let registry = streamLock.withLock({ _closedCaptionsRegistry }) {
            return registry.ensureTrack(for: self, options: options)
        }
        guard !isDetached else { return nil }
        if let existing = streamLock.withLock({ _closedCaptionsTrack }), !existing.isDetached {
            return existing
        }
        guard let created = FFmpegAssetTrack(closedCaptionsFor: self, options: options) else {
            return nil
        }
        return streamLock.withLock {
            if _isDetached {
                created.detachStream()
                created.subtitle?.shutdown()
                return nil
            }
            if let existing = _closedCaptionsTrack, !existing.isDetached {
                created.detachStream()
                created.subtitle?.shutdown()
                return existing
            }
            _closedCaptionsTrack = created
            return created
        }
    }

    func noteClosedCaptionsSourceVideo() -> Bool {
        guard let registry = streamLock.withLock({ _closedCaptionsRegistry }) else { return false }
        return registry.noteSourceVideoTrackID(trackID)
    }
    let isConvertNALSize: Bool
    var seekByBytes = false
    private var _additionalVideoFilters = [String]()
    private var _forceSoftwareDecode = false
    private var _didConfigureAutoRotate = false
    /// Derived per-item video filters (rotation, yadif). They belong to this
    /// track alone: `KSOptions` is shared by retries and playlist items, so
    /// appending to `options.videoFilters` used to rotate every later item too.
    var additionalVideoFilters: [String] {
        get { streamLock.withLock { _additionalVideoFilters } }
        set { streamLock.withLock { _additionalVideoFilters = newValue } }
    }
    /// Set when this track must decode in software (rotation filters, yadif).
    /// Kept per track for the same reason; `options.hardwareDecode` is shared.
    var forceSoftwareDecode: Bool {
        get { streamLock.withLock { _forceSoftwareDecode } }
        set { streamLock.withLock { _forceSoftwareDecode = newValue } }
    }
    var didConfigureAutoRotate: Bool {
        get { streamLock.withLock { _didConfigureAutoRotate } }
        set { streamLock.withLock { _didConfigureAutoRotate = newValue } }
    }
    public var description: String {
        var description = codecName
        if let formatName {
            description += ", \(formatName)"
        }
        if bitsPerRawSample > 0 {
            description += "(\(bitsPerRawSample.kmFormatted) bit)"
        }
        if let audioDescriptor {
            description += ", \(audioDescriptor.sampleRate)Hz"
            description += ", \(audioDescriptor.channel.description)"
        }
        if mediaType == .video {
            if let dimensions = Self.displayDimensions(for: naturalSize) {
                description += ", \(dimensions)"
            }
            description += String(format: ", %.2f fps", nominalFrameRate)
        }
        if bitRate > 0 {
            description += ", \(bitRate.kmFormatted)bps"
        }
        if let language {
            description += "(\(language))"
        }
        return description
    }

    convenience init?(stream: UnsafeMutablePointer<AVStream>, containerStartTime: CMTime = .zero, selectionChanged: @escaping () -> Void) {
        guard let source = stream.pointee.codecpar else { return nil }
        self.init(copying: source)
        let codecpar = self.codecpar.pointee
        isAttachedPicture = stream.pointee.disposition & AV_DISPOSITION_ATTACHED_PIC != 0
        self.selectionChanged = selectionChanged
        streamLock.withLock { _stream = stream }
        let metadata = toDictionary(stream.pointee.metadata)
        if let value = metadata["variant_bitrate"] ?? metadata["BPS"], let bitRate = Int64(value) {
            self.bitRate = bitRate
        }
        trackID = stream.pointee.index
        var timebase = Timebase(stream.pointee.time_base)
        if timebase.num <= 0 || timebase.den <= 0 {
            timebase = Timebase(num: 1, den: 1000)
        }
        startTime = containerStartTime
        self.timebase = timebase
        avgFrameRate = Timebase(stream.pointee.avg_frame_rate)
        realFrameRate = Timebase(stream.pointee.r_frame_rate)
        if mediaType == .audio {
            var frameSize = codecpar.frame_size
            if frameSize < 1 {
                // timebase.num can be 0 for a corrupt container: dividing by it
                // would trap. Clamp to at least one sample.
                frameSize = max(1, timebase.den / max(1, timebase.num))
            }
            nominalFrameRate = max(Float(codecpar.sample_rate / frameSize), 48)
        } else {
            let rate: Double
            if stream.pointee.duration > 0, stream.pointee.nb_frames > 0, stream.pointee.nb_frames != stream.pointee.duration {
                rate = Double(stream.pointee.nb_frames) * Double(timebase.den) / (Double(stream.pointee.duration) * Double(timebase.num))
            } else if avgFrameRate.den > 0, avgFrameRate.num > 0 {
                rate = Double(avgFrameRate.num) / Double(avgFrameRate.den)
            } else {
                rate = 0
            }
            hasMeasuredFrameRate = rate.isFinite && rate > 0 && rate <= 240
            nominalFrameRate = hasMeasuredFrameRate ? Float(rate) : 24
        }

        if let value = metadata["language"], value != "und" {
            languageCode = value
        } else {
            languageCode = nil
        }
        if let value = metadata["title"] {
            name = value
        } else {
            name = languageCode ?? codecName
        }
        // AV_DISPOSITION_DEFAULT
        if mediaType == .subtitle {
            // Subtitle rendering belongs to the app's Go overlay: enabling
            // every text track here started one decoder per subtitle stream on
            // multi-subtitle MKVs. Only forced image subtitles (burned into the
            // picture) keep their historical auto-enable behaviour.
            isEnabled = isImageSubtitle && stream.pointee.disposition & AV_DISPOSITION_FORCED == AV_DISPOSITION_FORCED
            if stream.pointee.disposition & AV_DISPOSITION_HEARING_IMPAIRED == AV_DISPOSITION_HEARING_IMPAIRED {
                name += "(hearing impaired)"
            }
        }
        //        var buf = [Int8](repeating: 0, count: 256)
        //        avcodec_string(&buf, buf.count, codecpar, 0)
    }

    convenience init?(codecpar: AVCodecParameters) {
        var codecpar = codecpar
        self.init(copying: &codecpar)
    }

    /// Creates a synthetic in-band CEA-608 closed-caption track paired with a
    /// video stream. Always discoverable regardless of `autoSelectEmbedSubtitle`,
    /// and starts disabled when automatic subtitle selection is off so the
    /// picker can expose and toggle it manually.
    convenience init?(closedCaptionsFor videoTrack: FFmpegAssetTrack, options: KSOptions, sharedTrackID: Int32? = nil) {
        var codecpar = AVCodecParameters()
        codecpar.codec_type = AVMEDIA_TYPE_SUBTITLE
        codecpar.codec_id = AV_CODEC_ID_EIA_608
        self.init(copying: &codecpar)
        trackID = sharedTrackID ?? Self.closedCaptionsTrackID(forVideoTrackID: videoTrack.trackID)
        name = "Closed Captions"
        startTime = videoTrack.startTime
        timebase = videoTrack.timebase
        let subtitle = SyncPlayerItemTrack<SubtitleFrame>(mediaType: .subtitle, frameCapacity: 255, options: options)
        subtitle.timestampsMayDiscontinue = true
        self.subtitle = subtitle
        subtitle.decode()
        isEnabled = options.autoSelectEmbedSubtitle
    }

    private init?(copying source: UnsafePointer<AVCodecParameters>) {
        var allocation = avcodec_parameters_alloc()
        guard let parameters = allocation else { return nil }
        defer { avcodec_parameters_free(&allocation) }
        guard avcodec_parameters_copy(parameters, source) >= 0 else { return nil }
        let codecpar = parameters.pointee
        bitsPerRawSample = min(max(codecpar.bits_per_raw_sample, 0), 64)
        bitRate = codecpar.bit_rate
        // codec_tag byte order is LSB first CMFormatDescription.MediaSubType(rawValue: codecpar.codec_tag.bigEndian)
        let codecType = codecpar.codec_id.mediaSubType
        codecName = avcodec_descriptor_get(codecpar.codec_id).map { Self.codecName(for: $0.pointee) } ?? ""
        fieldOrder = UInt8(exactly: codecpar.field_order.rawValue).flatMap(FFmpegFieldOrder.init(rawValue:)) ?? .unknown
        var formatDescriptionOut: CMFormatDescription?
        if codecpar.codec_type == AVMEDIA_TYPE_AUDIO {
            mediaType = .audio
            audioDescriptor = AudioDescriptor(codecpar: codecpar)
            isConvertNALSize = false
            bitDepth = 0
            let layout = codecpar.ch_layout
            // nb_channels and the sample size both come from the bitstream.
            // A negative channel count trapped `UInt32(_:)`, and the
            // multiplication could overflow; clamp both to a sane range.
            let channelCount = min(max(layout.safeChannelCount, 0), 64)
            let channelsPerFrame = UInt32(channelCount)
            let sampleFormat = AVSampleFormat(codecpar.format)
            let bytesPerSample = UInt32(clamping: max(0, av_get_bytes_per_sample(sampleFormat)))
            let (bytesPerFrame, frameOverflow) = bytesPerSample.multipliedReportingOverflow(by: channelsPerFrame)
            // A refused layout still needs a usable ASBD: 0 bytes per frame
            // silently produced a broken format description, so fall back to
            // the packed 32-bit float stereo the resampler always outputs.
            let formatBytesPerFrame = frameOverflow ? 8 : bytesPerFrame
            let formatChannels = frameOverflow ? UInt32(2) : channelsPerFrame
            let formatBytesPerSample = frameOverflow ? UInt32(4) : bytesPerSample
            let formatFlags = ((sampleFormat == AV_SAMPLE_FMT_FLT || sampleFormat == AV_SAMPLE_FMT_DBL) ? kAudioFormatFlagIsFloat : sampleFormat == AV_SAMPLE_FMT_U8 ? 0 : kAudioFormatFlagIsSignedInteger) | kAudioFormatFlagIsPacked
            var audioStreamBasicDescription = AudioStreamBasicDescription(mSampleRate: Float64(max(0, codecpar.sample_rate)), mFormatID: codecType.rawValue, mFormatFlags: formatFlags, mBytesPerPacket: formatBytesPerFrame, mFramesPerPacket: 1, mBytesPerFrame: formatBytesPerFrame, mChannelsPerFrame: formatChannels, mBitsPerChannel: formatBytesPerSample * 8, mReserved: 0)
            _ = CMAudioFormatDescriptionCreate(allocator: kCFAllocatorDefault, asbd: &audioStreamBasicDescription, layoutSize: 0, layout: nil, magicCookieSize: 0, magicCookie: nil, extensions: nil, formatDescriptionOut: &formatDescriptionOut)
            if let name = av_get_sample_fmt_name(sampleFormat) {
                formatName = String(cString: name)
            } else {
                formatName = nil
            }
        } else if codecpar.codec_type == AVMEDIA_TYPE_VIDEO {
            audioDescriptor = nil
            mediaType = .video
            if codecpar.nb_coded_side_data > 0, let sideDatas = codecpar.coded_side_data {
                for i in 0 ..< codecpar.nb_coded_side_data {
                    let sideData = sideDatas[Int(i)]
                    // A side-data payload is a raw buffer whose size comes from
                    // the container: rebinding without checking `data` and
                    // `size` read past the allocation on a malformed stream.
                    if sideData.type == AV_PKT_DATA_DOVI_CONF {
                        guard let raw = sideData.data,
                              sideData.size == MemoryLayout<DOVIDecoderConfigurationRecord>.size
                        else { continue }
                        dovi = raw.withMemoryRebound(to: DOVIDecoderConfigurationRecord.self, capacity: 1) { $0.pointee }
                    } else if sideData.type == AV_PKT_DATA_DISPLAYMATRIX {
                        // av_display_rotation_get reads a 3x3 int32 matrix.
                        let matrixSize = 9 * MemoryLayout<Int32>.size
                        guard let raw = sideData.data, sideData.size == matrixSize else { continue }
                        let angle = raw.withMemoryRebound(to: Int32.self, capacity: 9) { -av_display_rotation_get($0) }
                        // A singular / zeroed matrix yields NaN, and the old
                        // `Int(...) % 360` then trapped. Normalise into
                        // 0..<360 so -90° reports 270 instead of a negative
                        // rotation the app would ignore.
                        guard angle.isFinite else { continue }
                        let rounded = angle.rounded()
                        guard let whole = Int(exactly: rounded) else { continue }
                        rotation = Int16(((whole % 360) + 360) % 360)
                    }
                }
            }
            let sar = codecpar.sample_aspect_ratio.size
            var extradataSize = Int32(0)
            var extradata = codecpar.extradata
            let atomsData: Data?
            if let extradata, codecpar.extradata_size > 0 {
                extradataSize = codecpar.extradata_size
                var atoms = Data(bytes: extradata, count: Int(extradataSize))
                isConvertNALSize = codecpar.codec_id == AV_CODEC_ID_H264 && atoms.count >= 5 && atoms[0] == 1 && atoms[4] == 0xFE
                if isConvertNALSize {
                    atoms[4] = 0xFF
                }
                atomsData = atoms
            } else {
                if codecType.rawValue == kCMVideoCodecType_VP9 {
                    // ff_videotoolbox_vpcc_extradata_create
                    var ioContext: UnsafeMutablePointer<AVIOContext>?
                    guard avio_open_dyn_buf(&ioContext) == 0 else {
                        return nil
                    }
                    ff_isom_write_vpcc(nil, ioContext, nil, 0, parameters)
                    extradataSize = avio_close_dyn_buf(ioContext, &extradata)
                    guard let extradata else {
                        return nil
                    }
                    // avio_close_dyn_buf hands ownership of the buffer to us.
                    defer { av_free(extradata) }
                    guard extradataSize >= 0 else {
                        return nil
                    }
                    var data = Data()
                    var array: [UInt8] = [1, 0, 0, 0]
                    data.append(&array, count: 4)
                    data.append(extradata, count: Int(extradataSize))
                    atomsData = data
                } else {
                    atomsData = nil
                }
                isConvertNALSize = false
            }
            let format = AVPixelFormat(rawValue: codecpar.format)
            bitDepth = max(format.bitDepth, bitsPerRawSample)
            let depth = Int32(clamping: Int64(bitDepth) * Int64(max(1, format.planeCount)))
            let fullRange = format.isFullRange(codecpar.color_range)
            let dic: NSMutableDictionary = [
                kCVImageBufferChromaLocationBottomFieldKey: kCVImageBufferChromaLocation_Left,
                kCVImageBufferChromaLocationTopFieldKey: kCVImageBufferChromaLocation_Left,
                kCMFormatDescriptionExtension_Depth: depth,
                kCMFormatDescriptionExtension_FullRangeVideo: fullRange,
                codecType.rawValue == kCMVideoCodecType_HEVC ? "EnableHardwareAcceleratedVideoDecoder" : "RequireHardwareAcceleratedVideoDecoder": true,
            ]
            // kCMFormatDescriptionExtension_BitsPerComponent
            if let atomsData {
                dic[kCMFormatDescriptionExtension_SampleDescriptionExtensionAtoms] = [codecType.rawValue.avc: atomsData]
            }
            dic[kCVPixelBufferPixelFormatTypeKey] = format.osType(fullRange: fullRange)
            dic[kCVImageBufferPixelAspectRatioKey] = sar.aspectRatio
            let transferFunction = codecpar.color_trc.resolvedTransferFunction(
                primaries: codecpar.color_primaries, space: codecpar.color_space, bitDepth: bitDepth
            )
            let inferredHLG = codecpar.color_trc != AVCOL_TRC_ARIB_STD_B67 && transferFunction == kCVImageBufferTransferFunction_ITU_R_2100_HLG
            let primaries = inferredHLG ? kCVImageBufferColorPrimaries_ITU_R_2020 : codecpar.color_primaries.colorPrimaries
            let matrix = inferredHLG ? kCVImageBufferYCbCrMatrix_ITU_R_2020 : codecpar.color_space.ycbcrMatrix
            dic[kCVImageBufferColorPrimariesKey] = primaries as String?
            dic[kCVImageBufferTransferFunctionKey] = transferFunction as String?
            dic[kCVImageBufferYCbCrMatrixKey] = matrix as String?
            // swiftlint:disable line_length
            _ = CMVideoFormatDescriptionCreate(allocator: kCFAllocatorDefault, codecType: codecType.rawValue, width: codecpar.width, height: codecpar.height, extensions: dic, formatDescriptionOut: &formatDescriptionOut)
            // swiftlint:enable line_length
            if let name = av_get_pix_fmt_name(format) {
                formatName = String(cString: name)
            } else {
                formatName = nil
            }
        } else if codecpar.codec_type == AVMEDIA_TYPE_SUBTITLE {
            mediaType = .subtitle
            audioDescriptor = nil
            formatName = nil
            bitDepth = 0
            isConvertNALSize = false
            _ = CMFormatDescriptionCreate(allocator: kCFAllocatorDefault, mediaType: kCMMediaType_Subtitle, mediaSubType: codecType.rawValue, extensions: nil, formatDescriptionOut: &formatDescriptionOut)
        } else {
            bitDepth = 0
            return nil
        }
        formatDescription = formatDescriptionOut
        isImageSubtitle = [AV_CODEC_ID_DVD_SUBTITLE, AV_CODEC_ID_DVB_SUBTITLE, AV_CODEC_ID_DVB_TELETEXT, AV_CODEC_ID_HDMV_PGS_SUBTITLE].contains(codecpar.codec_id)
        trackID = 0
        ownedCodecParameters = parameters
        allocation = nil
    }

    static func displayDimensions(for size: CGSize) -> String? {
        guard size.width.isFinite, size.height.isFinite,
              let width = Int(exactly: size.width.rounded()), let height = Int(exactly: size.height.rounded())
        else { return nil }
        return "\(width)x\(height)"
    }

    static func codecName(for descriptor: AVCodecDescriptor) -> String {
        guard let name = descriptor.name else { return "" }
        let codecName = String(cString: name)
        guard let profileName = descriptor.profiles?.pointee.name else { return codecName }
        return "\(codecName) (\(String(cString: profileName)))"
    }

    deinit {
        var allocation: UnsafeMutablePointer<AVCodecParameters>? = ownedCodecParameters
        avcodec_parameters_free(&allocation)
    }

    public var naturalSize: CGSize {
        if let formatDescription {
            return formatDescription.naturalSize
        }
        let parameters = codecpar.pointee
        let sar = parameters.sample_aspect_ratio.size
        return CGSize(width: CGFloat(parameters.width), height: CGFloat(parameters.height) * sar.height / sar.width)
    }

    func createContext(options: KSOptions, hardwareDecode: Bool? = nil) throws -> UnsafeMutablePointer<AVCodecContext> {
        try withExtendedLifetime(self) {
            var parameters = codecpar.pointee
            let context = try parameters.createContext(options: options, hardwareDecode: hardwareDecode)
            if mediaType == .subtitle {
                context.pointee.pkt_timebase = timebase.rational
            }
            return context
        }
    }

    public var isEnabled: Bool {
        get { streamLock.withLock { streamEnabled } }
        set {
            // Every stream is discarded at open; only the selected audio/video/
            // subtitle track (or a forced image subtitle) is read. Text
            // subtitles used to be forced to DEFAULT here, so deselecting them
            // kept every subtitle decoder running for nothing.
            let changed = streamLock.withLock {
                let enabled = !_isDetached && newValue
                guard enabled != streamEnabled else { return false }
                streamEnabled = enabled
                return true
            }
            if changed { selectionChanged?() }
        }
    }
}

extension FFmpegAssetTrack {
    var pixelFormatType: OSType? {
        let parameters = codecpar.pointee
        let format = AVPixelFormat(parameters.format)
        // VideoToolbox supplies a Core Video buffer and can request a packed
        // destination even when FFmpeg describes the source as planar.
        if format.isPlanar444Alpha {
            return kCVPixelFormatType_4444AYpCbCr16
        }
        return format.osType(fullRange: formatDescription?.fullRangeVideo ?? format.isFullRange(parameters.color_range))
    }

    /// Channel count the container declares for this audio stream, before the
    /// output layout is collapsed to stereo. macOS always renders two channels,
    /// so telemetry and the track picker would otherwise report every stream as
    /// 2ch/stereo (BUG-158).
    public var sourceChannelCount: Int {
        if let audioDescriptor {
            return audioDescriptor.sourceChannelCount
        }
        return codecpar.pointee.ch_layout.safeChannelCount
    }
}
