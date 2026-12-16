import Foundation

/// A machine running homebase.
public struct Machine: Codable, Hashable, Identifiable, Sendable {
    public var id: UUID
    public var name: String
    public var url: URL

    public init(id: UUID = UUID(), name: String, url: URL) {
        self.id = id
        self.name = name
        self.url = url
    }

    public var statusURL: URL { url.appending(path: "api/status") }

    /// Reads what someone types for an address: "mini", "mini:9000",
    /// "100.80.1.2" or a whole URL. The port is homebase's usual 8090 unless
    /// given. Nil if it can't be one.
    public static func address(_ typed: String) -> URL? {
        var text = typed.trimmingCharacters(in: .whitespaces)
        if !text.contains("://") { text = "http://" + text }
        guard var parts = URLComponents(string: text), let scheme = parts.scheme?.lowercased(), ["http", "https"].contains(scheme),
            let host = parts.host, !host.isEmpty, !text.contains(" ")
        else { return nil }
        if parts.port == nil, scheme == "http" { parts.port = 8090 }
        parts.path = "/"
        parts.query = nil
        parts.fragment = nil
        parts.user = nil
        parts.password = nil
        return parts.url
    }

    /// Whether a link is one of this homebase's own pages, which stay in the
    /// window. Everything else (your apps, GitHub…) opens in the browser.
    public func owns(_ link: URL) -> Bool {
        func origin(_ u: URL) -> [String] { [u.scheme?.lowercased() ?? "", u.host()?.lowercased() ?? "", "\(u.port ?? (u.scheme == "https" ? 443 : 80))"] }
        return origin(link) == origin(url) || link.scheme == "about"
    }
}

/// The machine list as kept in the app's settings: a JSON string.
public enum MachineList {
    public static let first = [Machine(name: "arkans-pc1", url: URL(string: "http://arkans-pc1:8090/")!)]

    public static func read(_ saved: String?) -> [Machine] {
        guard let saved, let list = try? JSONDecoder().decode([Machine].self, from: Data(saved.utf8)) else { return first }
        return list
    }

    public static func write(_ list: [Machine]) -> String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return (try? encoder.encode(list)).map { String(decoding: $0, as: UTF8.self) } ?? "[]"
    }
}
