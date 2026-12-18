import Foundation

public struct HTTPRequest: Sendable {
    public var method: String
    public var path: String
    public var query: String?
    public var headers: [String: String]  // imena v malih črkah
    public var body: Data
    public var peer = ""  // IP odjemalca
    public var device: Noise.Device?  // minigw z dokazom naprave (šifrirana povezava)
    public var peerPort: UInt16 = 0  // vrata odjemalca (skrbniški API poišče njegov proces)
    public var noiseHash: Data?  // h rokovanja Noise te povezave (dokaz MGW-Admin); nil = navaden HTTP
    public var encrypted: Bool { noiseHash != nil }  // povezava Noise (ne brskalnik): skrbniški API ne preverja glave Host

    public func header(_ name: String) -> String? { headers[name.lowercased()] }
}

public enum ParseResult: Sendable {
    case needMore
    case request(HTTPRequest)
    case error(Int, String)
}

/// HTTP/1.1 brez keep-alive: ena zahteva na povezavo, odgovor se zaključi z zaprtjem.
public enum HTTPParser {
    public static let maxHead = 64 * 1024
    public static let maxBody = 64 * 1024 * 1024

    /// headOnly: zahteva z glavo in praznim telesom, ko je glava cela (L1: žeton pred velikim telesom).
    public static func parse(_ buf: Data, headOnly: Bool = false) -> ParseResult {
        guard let sep = buf.range(of: Data("\r\n\r\n".utf8)) else {
            return buf.count > maxHead ? .error(431, "Request header too large") : .needMore
        }
        guard sep.lowerBound - buf.startIndex <= maxHead,
              let head = String(data: buf.subdata(in: buf.startIndex..<sep.lowerBound), encoding: .utf8)
        else { return .error(400, "Bad request header") }

        var lines = head.components(separatedBy: "\r\n")
        let first = lines.removeFirst().split(separator: " ")
        guard first.count == 3, first[2].hasPrefix("HTTP/1.") else { return .error(400, "Bad request line") }

        var headers: [String: String] = [:]
        for line in lines {
            // 0.6.0 sec-fix F1: a header line the Go gateway's parser would read differently is refused (obs-fold, a name that is not an
            // RFC 7230 token such as `X-Minigw-Project : 7` or one with a no-break space, a bare CR or LF): nothing can forge the project header
            guard let colon = line.firstIndex(of: ":"), colon > line.startIndex,
                  line[..<colon].utf8.allSatisfy(Projects.isTokenByte), !line.utf8.contains(where: { $0 == 0x0a || $0 == 0x0d })
            else { return .error(400, "Bad header line") }
            let name = line[..<colon].lowercased()
            if name == "x-minigw-project", headers[name] != nil { return .error(400, "More than one X-Minigw-Project header") }
            let value = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
            if name == "authorization", let old = headers[name] { headers[name] = old + "," + value }
            else { headers[name] = value }
        }
        if headers["transfer-encoding"] != nil { return .error(411, "Chunked request bodies are not supported") }
        guard let length = Int(headers["content-length"] ?? "0"), length >= 0 else { return .error(400, "Bad Content-Length") }
        guard length <= maxBody else { return .error(413, "Request body too large") }

        let bodyStart = sep.upperBound
        guard headOnly || buf.endIndex - bodyStart >= length else { return .needMore }

        let target = first[1].split(separator: "?", maxSplits: 1)
        return .request(HTTPRequest(
            method: String(first[0]),
            path: String(target.first ?? ""),
            query: target.count > 1 ? String(target[1]) : nil,
            headers: headers,
            body: headOnly ? Data() : buf.subdata(in: bodyStart..<bodyStart + length)
        ))
    }
}

public enum HTTPResponse {
    public static func head(status: Int, headers: [(String, String)], contentLength: Int? = nil) -> Data {
        var s = "HTTP/1.1 \(status) \(reason(status))\r\n"
        for (k, v) in headers { s += "\(k): \(v)\r\n" }
        if let n = contentLength { s += "Content-Length: \(n)\r\n" }
        s += "Connection: close\r\n\r\n"
        return Data(s.utf8)
    }

    static func reason(_ status: Int) -> String {
        [200: "OK", 201: "Created", 204: "No Content", 206: "Partial Content", 207: "Multi-Status",
         400: "Bad Request", 401: "Unauthorized", 403: "Forbidden", 404: "Not Found", 405: "Method Not Allowed", 409: "Conflict", 412: "Precondition Failed", 426: "Upgrade Required",
         411: "Length Required", 413: "Payload Too Large", 429: "Too Many Requests", 431: "Request Header Fields Too Large",
         500: "Internal Server Error", 502: "Bad Gateway", 503: "Service Unavailable", 504: "Gateway Timeout"][status] ?? "Status"
    }
}

public protocol ResponseWriter: Sendable {
    func write(_ data: Data) async throws
    func close()
}
