import AppKit
import HomebaseCore
import Observation

/// The machines, and how each was when last asked.
@MainActor @Observable
final class Fleet {
    struct Reading {
        var status: Status? // the latest one that arrived, kept while the machine is away
        var answering: Bool?
        var lastSeen: Date?
    }

    private(set) var machines: [Machine]
    private(set) var readings: [Machine.ID: Reading] = [:]
    var selection: Machine.ID?
    /// The window is open, so readings should be fresh.
    var watched = false { didSet { if watched && !oldValue { refresh() } } }

    /// A test run brings its own list: `open --env HOMEBASE_MACHINES='[…]'`.
    /// Yours isn't read or changed then.
    private let testList = ProcessInfo.processInfo.environment["HOMEBASE_MACHINES"]
    private let session: URLSession
    private var loop: Task<Void, Never>?

    init() {
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = 6
        config.waitsForConnectivity = false
        session = URLSession(configuration: config)
        machines = MachineList.read(testList ?? UserDefaults.standard.string(forKey: "machines"))
        selection = machines.first?.id
        restart()
    }

    subscript(id: Machine.ID?) -> Machine? { machines.first { $0.id == id } }

    func reading(_ m: Machine) -> Reading { readings[m.id] ?? Reading() }

    /// Apps in trouble on machines that answer. A machine that's simply off
    /// isn't trouble: a desktop PC is off a lot.
    var troubled: Int {
        machines.reduce(0) { n, m in n + (reading(m).answering == true ? reading(m).status?.inTrouble.count ?? 0 : 0) }
    }

    // MARK: asking

    private func restart() {
        loop?.cancel()
        loop = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                await ask()
                try? await Task.sleep(for: .seconds(watched ? 5 : 30))
            }
        }
    }

    func refresh() { restart() }

    private func ask() async {
        await withTaskGroup(of: (Machine, Status?).self) { group in
            for m in machines {
                group.addTask { [session] in
                    var request = URLRequest(url: m.statusURL)
                    request.cachePolicy = .reloadIgnoringLocalCacheData
                    guard let (data, response) = try? await session.data(for: request), (response as? HTTPURLResponse)?.statusCode == 200 else { return (m, nil) }
                    return (m, try? Status.decode(data))
                }
            }
            for await (m, status) in group where !Task.isCancelled && machines.contains(m) {
                var r = reading(m)
                r.answering = status != nil
                if let status { (r.status, r.lastSeen) = (status, .now) }
                readings[m.id] = r
            }
        }
        NSApp.dockTile.badgeLabel = troubled > 0 ? "\(troubled)" : nil
    }

    // MARK: editing the list

    func add(_ m: Machine) {
        machines.append(m)
        selection = m.id
        save()
    }

    func update(_ m: Machine) {
        guard let i = machines.firstIndex(where: { $0.id == m.id }) else { return }
        if machines[i].url != m.url {
            readings[m.id] = nil // another address may be another machine
            Dashboards.shared.forget(m.id)
        }
        machines[i] = m
        save()
    }

    func remove(_ id: Machine.ID) {
        machines.removeAll { $0.id == id }
        readings[id] = nil
        Dashboards.shared.forget(id)
        if selection == id { selection = machines.first?.id }
        save()
    }

    func move(from: IndexSet, to: Int) {
        machines.move(fromOffsets: from, toOffset: to)
        save()
    }

    private func save() {
        if testList == nil { UserDefaults.standard.set(MachineList.write(machines), forKey: "machines") }
        refresh()
    }
}
