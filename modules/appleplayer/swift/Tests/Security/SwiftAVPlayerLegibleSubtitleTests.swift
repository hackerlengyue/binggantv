import AVFoundation
import Network
import Testing
@testable import KSPlayer

@MainActor
@Suite(.mediaFixture)
struct SwiftAVPlayerLegibleSubtitleTests {
    @Test(arguments: [false, true])
    func listsAndTogglesHLSSubtitles(hasSecondSubtitle: Bool) async throws {
        let server = try LegibleHLSFixture(hasSecondSubtitle: hasSecondSubtitle)
        defer { server.stop() }
        try await wait { (server.port?.rawValue ?? 0) > 0 }
        let port = try #require(server.port)
        let url = try #require(URL(string: "http://127.0.0.1:\(port.rawValue)/master.m3u8"))

        let options = KSOptions()
        options.autoSelectEmbedSubtitle = false
        let engine = KSAVPlayer(url: url, options: options)
        defer {
            engine.shutdown()
            #expect(engine.tracks(mediaType: .subtitle).isEmpty)
        }
        engine.prepareToPlay()
        try await wait { engine.isReadyToPlay || engine.player.currentItem?.status == .failed }
        let item = try #require(engine.player.currentItem)
        let ready = engine.isReadyToPlay
        try #require(ready, "AVPlayer item error: \(String(describing: item.error))")

        let group = try #require(try await item.asset.loadMediaSelectionGroup(for: .legible))
        try #require(group.allowsEmptySelection)
        let defaultOption = try #require(group.defaultOption)
        #expect(defaultOption.extendedLanguageTag == "en")

        let audio = engine.tracks(mediaType: .audio)
        #expect(Set(audio.compactMap(\.languageCode)) == ["en", "de"])
        let subtitles = engine.tracks(mediaType: .subtitle)
        let expectedLanguages: Set<String> = hasSecondSubtitle ? ["en", "fr"] : ["en"]
        #expect(Set(subtitles.compactMap(\.languageCode)) == expectedLanguages)
        try #require(subtitles.count == expectedLanguages.count)

        let renditionIDs = (audio + subtitles).map(\.trackID)
        let itemTrackIDs = item.tracks.compactMap { $0.assetTrack?.trackID }
        #expect(!itemTrackIDs.isEmpty)
        #expect(renditionIDs.allSatisfy { $0 >= 0 })
        #expect(Set(renditionIDs).count == renditionIDs.count)
        #expect(Set(renditionIDs).isDisjoint(with: itemTrackIDs))

        #expect(subtitles.allSatisfy { !$0.isEnabled })
        #expect(item.currentMediaSelection.selectedMediaOption(in: group) == nil)

        let english = try #require(subtitles.first { $0.languageCode == "en" })
        engine.select(track: english)
        try await wait { english.isEnabled }
        #expect(item.currentMediaSelection.selectedMediaOption(in: group) == defaultOption)

        if hasSecondSubtitle {
            let french = try #require(subtitles.first { $0.languageCode == "fr" })
            french.isEnabled = false
            #expect(english.isEnabled)
            engine.select(track: french)
            try await wait { french.isEnabled && !english.isEnabled }
            #expect(item.currentMediaSelection.selectedMediaOption(in: group)?.extendedLanguageTag == "fr")
        }

        // The bridge's Off action writes false to every subtitle track.
        for track in subtitles { track.isEnabled = false }
        try await wait { subtitles.allSatisfy { !$0.isEnabled } }
        #expect(item.currentMediaSelection.selectedMediaOption(in: group) == nil)
    }

    private func wait(_ condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while !condition() {
            try #require(ContinuousClock.now < deadline)
            try await Task.sleep(for: .milliseconds(10))
        }
    }
}

private final class LegibleHLSFixture {
    private let queue = DispatchQueue(label: "LegibleHLSFixture")
    private let listener: NWListener
    var port: NWEndpoint.Port? { listener.port }

    init(hasSecondSubtitle: Bool) throws {
        let fixtures = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures")
        let french = "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"captions\",NAME=\"French\",LANGUAGE=\"fr\",DEFAULT=NO,AUTOSELECT=YES,URI=\"french.m3u8\""
        let master = """
        #EXTM3U
        #EXT-X-VERSION:3
        #EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="languages",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES
        #EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="languages",NAME="German",LANGUAGE="de",DEFAULT=NO,AUTOSELECT=YES,URI="german.m3u8"
        #EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="captions",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="english.m3u8"
        \(hasSecondSubtitle ? french + "\n" : "")#EXT-X-STREAM-INF:BANDWIDTH=140000,CODECS="avc1.42c00a,mp4a.40.2,wvtt",RESOLUTION=32x32,AUDIO="languages",SUBTITLES="captions"
        muxed.m3u8

        """
        func playlist(_ segment: String) -> Data {
            Data("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.1,\n\(segment)\n#EXT-X-ENDLIST\n".utf8)
        }
        func captions(_ text: String) -> Data {
            Data("WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:126000\n\n00:00:00.000 --> 00:00:01.000\n\(text)\n".utf8)
        }
        let m3u8 = "application/vnd.apple.mpegurl"
        let routes: [String: (type: String, body: Data)] = [
            "/master.m3u8": (m3u8, Data(master.utf8)),
            "/muxed.m3u8": (m3u8, playlist("muxed.ts")),
            "/german.m3u8": (m3u8, playlist("german.ts")),
            "/english.m3u8": (m3u8, playlist("english.vtt")),
            "/french.m3u8": (m3u8, playlist("french.vtt")),
            "/muxed.ts": ("video/mp2t", try Data(contentsOf: fixtures.appendingPathComponent("muxed.ts"))),
            "/german.ts": ("video/mp2t", try Data(contentsOf: fixtures.appendingPathComponent("german.ts"))),
            "/english.vtt": ("text/vtt", captions("Hello")),
            "/french.vtt": ("text/vtt", captions("Bonjour")),
        ]

        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        listener = try NWListener(using: parameters)
        listener.newConnectionHandler = { [queue] connection in
            connection.start(queue: queue)
            Self.receive(connection, routes: routes, buffered: Data())
        }
        listener.start(queue: queue)
    }

    func stop() { listener.cancel() }

    private static func receive(_ connection: NWConnection, routes: [String: (type: String, body: Data)], buffered: Data) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 8192) { data, _, done, error in
            guard let data, error == nil else { connection.cancel(); return }
            let request = buffered + data
            let headers = String(decoding: request, as: UTF8.self)
            guard headers.contains("\r\n\r\n") else {
                if done || request.count > 16384 {
                    connection.cancel()
                } else {
                    receive(connection, routes: routes, buffered: request)
                }
                return
            }
            let startLine = headers.components(separatedBy: "\r\n")[0].split(separator: " ")
            guard startLine.count >= 2 else { connection.cancel(); return }
            let route = routes[String(startLine[1])]
            let response = route ?? (type: "text/plain", body: Data())
            let status = route == nil ? 404 : 200
            let head = "HTTP/1.1 \(status) Fixture\r\nContent-Type: \(response.type)\r\nContent-Length: \(response.body.count)\r\nConnection: close\r\n\r\n"
            let body = startLine[0] == "HEAD" ? Data() : response.body
            connection.send(content: Data(head.utf8) + body, completion: .contentProcessed { _ in connection.cancel() })
        }
    }
}
