import Foundation
import Libavformat
import Libavutil
import Testing
@testable import KSPlayer

@Suite(.mediaFixture)
struct Wave36SwiftTLSVerifyTests {
    @Test func tlsOptionsPreserveCallerOverrides() throws {
        let url = try #require(URL(string: "https://localhost/movie.mp4"))
        let options = KSOptions()
        #expect(options.formatContextOptions["tls_verify"] as? Int == 1)
        #expect(options.formatContextOptions["ca_file"] == nil)

        options.formatContextOptions = ["ca_file": "/custom/ca.pem"]
        let customCA = options.inputFormatOptions(for: url)
        #expect(customCA["tls_verify"] as? Int == 1)
        #expect(customCA["ca_file"] as? String == "/custom/ca.pem")

        options.formatContextOptions["tls_verify"] = 0
        #expect(options.inputFormatOptions(for: url)["tls_verify"] as? Int == 0)
    }

    @Test(.timeLimit(.minutes(2)))
    func opensHTTPSMediaOnlyAfterTrustingItsCertificate() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false,
                                               attributes: [.posixPermissions: 0o700])
        defer { try? FileManager.default.removeItem(at: directory) }
        let fixture = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Fixtures/silent.mp4")
        let server = Process()
        server.currentDirectoryURL = directory
        server.executableURL = URL(fileURLWithPath: "/usr/bin/python3")
        server.arguments = ["-c", Self.serverScript, fixture.path]
        let ready = Pipe()
        server.standardOutput = ready
        try server.run()
        defer {
            if server.isRunning { server.terminate() }
            server.waitUntilExit()
        }
        let line = String(decoding: ready.fileHandleForReading.availableData, as: UTF8.self)
        let port = try #require(UInt16(line.trimmingCharacters(in: .whitespacesAndNewlines)))
        let url = try #require(URL(string: "https://127.0.0.1:\(port)/silent.mp4"))
        let options = KSOptions()
        options.formatContextOptions["rw_timeout"] = 30_000_000

        let requestMarker = directory.appendingPathComponent("received-get").path
        #expect(openMedia(url, options: options) < 0)
        #expect(!FileManager.default.fileExists(atPath: requestMarker))

        options.formatContextOptions["ca_file"] = directory.appendingPathComponent("cert.pem").path
        #expect(openMedia(url, options: options) == 0)
        #expect(FileManager.default.fileExists(atPath: requestMarker))
    }

    private func openMedia(_ url: URL, options: KSOptions) -> Int32 {
        var context: UnsafeMutablePointer<AVFormatContext>?
        var dictionary = options.inputFormatOptions(for: url).avOptions
        defer {
            avformat_close_input(&context)
            av_dict_free(&dictionary)
        }
        return avformat_open_input(&context, url.absoluteString, nil, &dictionary)
    }

    private static let serverScript = """
    import http.server, pathlib, signal, ssl, subprocess, sys

    signal.alarm(120)
    config = '''[req]
    distinguished_name = dn
    x509_extensions = extensions
    prompt = no
    [dn]
    CN = localhost
    [extensions]
    subjectAltName = IP:127.0.0.1
    basicConstraints = critical,CA:TRUE
    '''
    subprocess.run(['/usr/bin/openssl', 'req', '-newkey', 'rsa:2048', '-nodes',
                    '-x509', '-sha256', '-days', '1', '-config', '/dev/stdin',
                    '-keyout', 'key.pem', '-out', 'cert.pem'],
                   input=config.encode(), check=True, timeout=30, stderr=subprocess.PIPE)
    media = pathlib.Path(sys.argv[1]).read_bytes()

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            pathlib.Path('received-get').touch()
            self.send_response(200)
            self.send_header('Content-Type', 'video/mp4')
            self.send_header('Content-Length', str(len(media)))
            self.end_headers()
            self.wfile.write(media)

    server = http.server.HTTPServer(('127.0.0.1', 0), Handler)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain('cert.pem', 'key.pem')
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    print(server.server_port, flush=True)
    server.serve_forever()
    """
}
