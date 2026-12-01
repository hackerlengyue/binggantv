import AVFoundation

public enum PlaybackHTTPError {
    static let statusKey = "KSPlayerHTTPStatus"

    public static func statusCode(for error: Error, item: AVPlayerItem? = nil) -> Int {
        var current: Error? = error
        for _ in 0 ..< 6 {
            guard let cause = current else { break }
            if let avError = cause as? AVError {
                switch avError {
                case .httpBadRequest: return 400
                case .httpUnauthorized: return 401
                case .httpForbidden: return 403
                case .httpNotFound: return 404
                default: return statusCode(in: avError.message)
                }
            }
            let ns = cause as NSError
            if let code = ns.userInfo[statusKey] as? Int, (400 ... 599).contains(code) {
                return code
            }
            if let response = ns.userInfo.values.first(where: { $0 is HTTPURLResponse }) as? HTTPURLResponse,
               (400 ... 599).contains(response.statusCode) {
                return response.statusCode
            }
            for message in [ns.localizedDescription, ns.localizedFailureReason, ns.userInfo["NSDescription"] as? String] {
                guard let message else { continue }
                let code = statusCode(in: message)
                if code != 0 { return code }
            }
            current = ns.userInfo[NSUnderlyingErrorKey] as? Error
        }
        guard let event = item?.errorLog()?.events.last else { return 0 }
        let code = event.errorStatusCode
        return (400 ... 599).contains(code) ? code : statusCode(in: event.errorComment ?? "")
    }

    static func statusCode(in text: String) -> Int {
        let lower = text.lowercased()
        for marker in ["http error ", "http ", "server returned ", "status=", "status: ", "status "] {
            var range = lower.startIndex ..< lower.endIndex
            while let match = lower.range(of: marker, range: range) {
                let rest = lower[match.upperBound...]
                let digits = rest.prefix(3)
                if digits.count == 3, rest.dropFirst(3).first?.isNumber != true,
                   let code = Int(digits), (400 ... 599).contains(code) {
                    return code
                }
                range = match.upperBound ..< lower.endIndex
            }
        }
        return 0
    }

    static func isTerminal(_ status: Int) -> Bool {
        (400 ..< 500).contains(status) && status != 408 && status != 425 && status != 429
    }
}
