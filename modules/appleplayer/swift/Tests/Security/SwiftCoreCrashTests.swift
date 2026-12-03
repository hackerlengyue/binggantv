import CFNetwork
import CoreGraphics
import CoreMedia
import CoreVideo
import Foundation
import Libavcodec
import Libavutil
import Testing
@testable import KSPlayer

@Suite(.mediaFixture)
struct SwiftCoreCrashTests {
    @Test func fourCharCodesDecodeHighBytesAndPreserveNullTermination() {
        #expect(FourCharCode(0x80000001).string == "\u{FFFD}")
        #expect(FourCharCode(0xA96E616D).string == "\u{FFFD}nam")
        #expect(FourCharCode(0x61766331).string == "avc1")
        #expect(FourCharCode(0x61620063).string == "ab")
        #expect(FourCharCode(0x20616220).string == " ab ")
    }

    @Test(.enabled(if: MetalRender.device != nil))
    func ioSurfaceTexturesRejectOversizedDimensions() throws {
        func pixelBuffer(width: Int, height: Int) throws -> CVPixelBuffer {
            let attributes = [kCVPixelBufferIOSurfacePropertiesKey: [:]] as CFDictionary
            var buffer: CVPixelBuffer?
            try #require(CVPixelBufferCreate(nil, width, height, kCVPixelFormatType_32BGRA, attributes, &buffer) == kCVReturnSuccess)
            let result = try #require(buffer)
            try #require(CVPixelBufferGetIOSurface(result) != nil)
            return result
        }

        let valid = try pixelBuffer(width: 32, height: 16)
        let texture = try #require(MetalRender.texture(pixelBuffer: valid).first)
        #expect(texture.width == 32)
        #expect(texture.height == 16)
        for (width, height) in [(32_769, 2), (2, 32_769)] {
            let oversized = try pixelBuffer(width: width, height: height)
            #expect(MetalRender.texture(pixelBuffer: oversized).isEmpty)
        }
    }

    private func proxySettings(enabled: Int = 1, host: String = "proxy.example", port: Int = 8080) -> NSDictionary {
        [
            kCFNetworkProxiesHTTPEnable: enabled,
            kCFNetworkProxiesHTTPProxy: host,
            kCFNetworkProxiesHTTPPort: port,
        ]
    }

    @Test func systemProxyIsOptInAndRequiresEnabledSettings() {
        #expect(!KSOptions.useSystemHTTPProxy)
        #expect(systemHTTPProxyURL(from: proxySettings(enabled: 0)) == nil)
        #expect(systemHTTPProxyURL(from: proxySettings(enabled: 2)) == nil)
        #expect(systemHTTPProxyURL(from: [:]) == nil)
    }

    @Test func systemProxyValidatesPortsAndBracketsIPv6() {
        for port in [-1, 0, 65_536] {
            #expect(systemHTTPProxyURL(from: proxySettings(port: port)) == nil)
        }
        #expect(systemHTTPProxyURL(from: proxySettings(port: 1)) == "http://proxy.example:1")
        #expect(systemHTTPProxyURL(from: proxySettings(port: 65_535)) == "http://proxy.example:65535")
        #expect(systemHTTPProxyURL(from: proxySettings(host: "2001:db8::1")) == "http://[2001:db8::1]:8080")
        #expect(systemHTTPProxyURL(from: proxySettings(host: "[::1]")) == "http://[::1]:8080")
    }

    @Test func systemProxyRejectsInvalidHosts() {
        for host in ["", "proxy example", "proxy\t", "proxy\u{0000}example", "proxy\\example", "proxy/path",
                     "user@proxy", "proxy?query", "proxy#fragment", "proxy%2f", "proxy:1234", "[proxy]"] {
            #expect(systemHTTPProxyURL(from: proxySettings(host: host)) == nil)
        }
    }

    @Test func rgb24ImageAcceptsValidStorageAndRejectsInvalidSizes() throws {
        let pixels: [UInt8] = [255, 0, 0, 0]
        try pixels.withUnsafeBufferPointer { storage in
            let data = try #require(storage.baseAddress)
            let rgb = try #require(CGImage.make(rgbData: data, linesize: 4, width: 1, height: 1))
            #expect(rgb.bitsPerPixel == 24)
            #expect(rgb.bytesPerRow == 4)
            #expect(rgb.alphaInfo == .none)

            let rgba = try #require(CGImage.make(rgbData: data, linesize: 4, width: 1, height: 1, isAlpha: true))
            #expect(rgba.bitsPerPixel == 32)
            #expect(rgba.alphaInfo == .last)

            #expect(CGImage.make(rgbData: data, linesize: 2, width: 1, height: 1) == nil)
            #expect(CGImage.make(rgbData: data, linesize: 3, width: 1, height: 1, isAlpha: true) == nil)
            #expect(CGImage.make(rgbData: data, linesize: -1, width: 1, height: 1) == nil)
            #expect(CGImage.make(rgbData: data, linesize: 4, width: -1, height: 1) == nil)
            #expect(CGImage.make(rgbData: data, linesize: 4, width: 1, height: -1) == nil)
            #expect(CGImage.make(rgbData: data, linesize: 4, width: Int.max, height: 1) == nil)
            #expect(CGImage.make(rgbData: data, linesize: Int.max, width: 1, height: 2) == nil)
        }
    }

    @Test func videoTrackBoundsContainerSampleDepth() throws {
        var parameters = AVCodecParameters()
        parameters.codec_type = AVMEDIA_TYPE_VIDEO
        parameters.codec_id = AV_CODEC_ID_H264
        parameters.format = AV_PIX_FMT_YUV420P.rawValue
        parameters.width = 320
        parameters.height = 200

        for (raw, expected) in [(Int32.max, Int32(64)), (Int32.min, 0), (10, 10)] {
            parameters.bits_per_raw_sample = raw
            let track = try #require(FFmpegAssetTrack(codecpar: parameters))
            let format = try #require(track.formatDescription)
            #expect(track.bitsPerRawSample == expected)
            #expect(track.bitDepth == max(8, expected))
            #expect(format.depth == max(8, expected) * 3)
        }
    }
}
