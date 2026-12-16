import Foundation

/// What the app uses from a homebase's `/api/status` (internal/web/server.go).
/// Anything else in there is ignored, so either side can be updated first.
public struct Status: Decodable, Equatable, Sendable {
    public var host: String
    public var apps: [HostedApp]

    public init(host: String, apps: [HostedApp]) {
        self.host = host
        self.apps = apps
    }

    public static func decode(_ data: Data) throws -> Status {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(Status.self, from: data)
    }

    public var up: Int { apps.count { $0.condition == .up } }
    /// Apps that run on another machine, and here only while it's away.
    public var standingBy: Int { apps.count { $0.standby == true } }
    public var inTrouble: [HostedApp] { apps.filter { $0.condition == .trouble } }

    /// "9 of 11 running", and what's wrong if anything is.
    public var summary: String {
        let own = apps.count - standingBy
        if own == 0 && standingBy > 0 && inTrouble.isEmpty { return "Standing by for \(standingBy) app\(standingBy == 1 ? "" : "s")" }
        let running = "\(up) of \(own) running"
        return inTrouble.isEmpty ? running : "\(running), \(inTrouble.count) in trouble"
    }
}

/// One app a homebase looks after.
public struct HostedApp: Decodable, Equatable, Identifiable, Sendable {
    public struct Health: Decodable, Equatable, Sendable {
        public var ok: Bool
        public init(ok: Bool) { self.ok = ok }
    }

    public var name: String
    public var title: String
    public var url: String?
    public var state: String
    public var health: Health?
    public var externalOk: Bool?
    public var standby: Bool?
    public var attention: String? // it needs you to decide something

    public var id: String { name }

    public init(name: String, title: String, url: String? = nil, state: String, health: Health? = nil, externalOk: Bool? = nil, standby: Bool? = nil, attention: String? = nil) {
        self.name = name
        self.title = title
        self.url = url
        self.state = state
        self.health = health
        self.externalOk = externalOk
        self.standby = standby
        self.attention = attention
    }

    public enum Condition: Sendable {
        case up
        case trouble // it should be running and isn't, or doesn't answer
        case off // stopped on purpose, or on its way up or down
    }

    /// The same judgement as the dashboard's dots (visualState in app.js).
    public var condition: Condition {
        if attention != nil { return .trouble }
        return switch state {
        case "running": health?.ok == false ? .trouble : .up
        case "external": externalOk == true ? .up : .off
        case "crashed", "backoff": .trouble
        default: .off
        }
    }

    public var stateText: String {
        if let attention { return attention }
        return switch state {
        case "stopped" where standby == true: "Standing by"
        case "running": condition == .up ? "Running" : "Not answering"
        case "backoff": "Keeps crashing"
        case "external": condition == .up ? "Running" : "Running outside Homebase"
        default: state.capitalized
        }
    }

    /// Where to open it. Only web addresses: the list comes over the network.
    public var link: URL? {
        guard let url, let parsed = URL(string: url), ["http", "https"].contains(parsed.scheme?.lowercased()) else { return nil }
        return parsed
    }
}
