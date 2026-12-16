import HomebaseCore
import SwiftUI

struct MainWindow: View {
    @Environment(Fleet.self) private var fleet
    @State private var adding = false
    @State private var editing: Machine?

    var body: some View {
        @Bindable var fleet = fleet
        NavigationSplitView {
            List(selection: $fleet.selection) {
                Section("Machines") {
                    ForEach(fleet.machines) { m in
                        MachineRow(machine: m, reading: fleet.reading(m))
                            .contextMenu {
                                Button("Edit…") { editing = m }
                                Button("Remove", role: .destructive) { fleet.remove(m.id) }
                            }
                    }
                    .onMove(perform: fleet.move)
                }
            }
            .navigationSplitViewColumnWidth(min: 190, ideal: 220, max: 320)
            .safeAreaInset(edge: .bottom) {
                Button("Add Machine…", systemImage: "plus") { adding = true }
                    .buttonStyle(.borderless)
                    .padding(12)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        } detail: {
            if let m = fleet[fleet.selection] {
                Detail(machine: m).id(m)
            } else {
                ContentUnavailableView {
                    Label("No machines yet", systemImage: "house")
                } description: {
                    Text("Add one that runs Homebase to see its dashboard here.")
                } actions: {
                    Button("Add Machine…") { adding = true }
                }
            }
        }
        .sheet(isPresented: $adding) { MachineEditor(machine: nil) }
        .sheet(item: $editing) { MachineEditor(machine: $0) }
        .onAppear { fleet.watched = true }
        .onDisappear { fleet.watched = false }
    }
}

private struct MachineRow: View {
    let machine: Machine
    let reading: Fleet.Reading

    var body: some View {
        HStack(spacing: 10) {
            StatusDot(reading: reading)
            VStack(alignment: .leading, spacing: 1) {
                Text(machine.name)
                Text(reading.text).font(.caption).foregroundStyle(.secondary)
            }
        }
        .padding(.vertical, 3)
        .accessibilityElement(children: .combine)
    }
}

struct StatusDot: View {
    let reading: Fleet.Reading
    var body: some View {
        Circle().fill(color).frame(width: 9, height: 9).accessibilityHidden(true)
    }
    private var color: Color {
        guard reading.answering == true, let status = reading.status else { return .gray }
        return status.inTrouble.isEmpty ? .green : .orange
    }
}

extension Fleet.Reading {
    var text: String {
        switch answering {
        case nil: "Checking…"
        case true?: status?.summary ?? ""
        case false?: "Not answering"
        }
    }
}

/// A machine's dashboard, or why it isn't there.
private struct Detail: View {
    let machine: Machine
    @Environment(Fleet.self) private var fleet

    var body: some View {
        let reading = fleet.reading(machine)
        Group {
            switch reading.answering {
            case nil:
                ProgressView("Looking for \(machine.name)…")
            case false?:
                ContentUnavailableView {
                    Label("\(machine.name) isn't answering", systemImage: "moon.zzz")
                } description: {
                    Text(explanation(reading))
                } actions: {
                    Button("Try Again") { fleet.refresh() }
                }
            case true?:
                Answering(page: Dashboards.shared.page(machine))
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .navigationTitle(machine.name)
        .navigationSubtitle(reading.answering == true ? reading.text : "")
        .onChange(of: reading.answering) { old, new in
            // It was away: what the page shows is out of date.
            if old == false, new == true { Dashboards.shared.page(machine).load() }
        }
    }

    private func explanation(_ r: Fleet.Reading) -> String {
        let seen = r.lastSeen.map { "It last answered \($0.formatted(.relative(presentation: .named))). " } ?? ""
        return seen + "It may be off or asleep, or this Mac may not be connected to Tailscale. Its dashboard will appear here when it's back."
    }
}

private struct Answering: View {
    let page: Page
    var body: some View {
        DashboardView(page: page).id(ObjectIdentifier(page))
            .toolbar {
                ToolbarItem(placement: .navigation) {
                    Button("Back", systemImage: "chevron.left", action: page.back)
                        .disabled(!page.canGoBack)
                        .keyboardShortcut("[")
                }
                ToolbarItemGroup {
                    Button("Reload", systemImage: "arrow.clockwise", action: page.load)
                        .keyboardShortcut("r")
                    Button("Open in Browser", systemImage: "safari") { NSWorkspace.shared.open(page.view.url ?? page.machine.url) }
                }
            }
    }
}

/// Adds a machine, or changes one.
struct MachineEditor: View {
    let machine: Machine?
    @Environment(Fleet.self) private var fleet
    @Environment(\.dismiss) private var dismiss
    @State private var name = ""
    @State private var address = ""

    private var url: URL? { Machine.address(address) }

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text(machine == nil ? "Add a Machine" : "Edit \(machine!.name)").font(.headline)
            Form {
                TextField("Address", text: $address, prompt: Text("mini"))
                TextField("Name", text: $name, prompt: Text(url?.host() ?? "Same as its address"))
            }
            Text(url.map { "Homebase at \($0.absoluteString)" } ?? "Its Tailscale name is enough, like mini or arkans-pc1.")
                .font(.caption).foregroundStyle(.secondary)
            HStack {
                Spacer()
                Button("Cancel", role: .cancel) { dismiss() }.keyboardShortcut(.cancelAction)
                Button(machine == nil ? "Add" : "Save", action: save).keyboardShortcut(.defaultAction).disabled(url == nil)
            }
        }
        .padding(20)
        .frame(width: 380)
        .onAppear {
            guard let machine else { return }
            (name, address) = (machine.name, machine.url.absoluteString)
        }
    }

    private func save() {
        guard let url else { return }
        let typed = name.trimmingCharacters(in: .whitespaces)
        let title = typed.isEmpty ? url.host() ?? address : typed
        if let machine {
            fleet.update(Machine(id: machine.id, name: title, url: url))
        } else {
            fleet.add(Machine(name: title, url: url))
        }
        dismiss()
    }
}
