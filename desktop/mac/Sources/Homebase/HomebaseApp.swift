import HomebaseCore
import ServiceManagement
import SwiftUI

@main
struct HomebaseApp: App {
    @NSApplicationDelegateAdaptor private var delegate: AppDelegate
    @State private var fleet = Fleet()
    @AppStorage("menuBar") private var menuBar = true

    var body: some Scene {
        Window("Homebase", id: "main") {
            MainWindow().environment(fleet)
        }
        .defaultSize(width: 1180, height: 820)
        .defaultLaunchBehavior(.presented)
        .commands {
            CommandMenu("Machines") { MachineItems(shortcuts: true).environment(fleet) }
        }

        MenuBarExtra(isInserted: $menuBar) {
            MenuContent().environment(fleet)
        } label: {
            Image(systemName: fleet.troubled > 0 ? "exclamationmark.triangle.fill" : "house")
                .accessibilityLabel(fleet.troubled > 0 ? "Homebase: \(fleet.troubled) in trouble" : "Homebase")
        }

        Settings { SettingsView() }
    }
}

/// With the menu bar icon on, closing the window keeps the app running, Dock
/// icon included: on a full menu bar macOS hides the menu bar icon behind its
/// overflow button, and there must always be something to click. Without the
/// menu bar icon, closing the window quits.
final class AppDelegate: NSObject, NSApplicationDelegate {
    private var menuBar: Bool { UserDefaults.standard.object(forKey: "menuBar") as? Bool ?? true }

    /// Started by macOS at login: no window in your face.
    func applicationDidFinishLaunching(_ notification: Notification) {
        let event = NSAppleEventManager.shared().currentAppleEvent
        guard menuBar, event?.eventID == kAEOpenApplication,
            event?.paramDescriptor(forKeyword: keyAEPropData)?.enumCodeValue == keyAELaunchedAsLogInItem
        else { return }
        NSApp.windows.filter(\.canBecomeMain).forEach { $0.close() }
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { !menuBar }
}

/// Brings the app and its window forward, on a machine if one's given.
@MainActor
private func show(_ id: Machine.ID?, in fleet: Fleet, _ openWindow: OpenWindowAction) {
    if let id { fleet.selection = id }
    NSApp.activate()
    openWindow(id: "main")
}

/// Each machine: how it is, what's wrong, and its apps to open. In the menu
/// bar icon's menu and the app's Machines menu.
private struct MachineItems: View {
    var shortcuts = false
    @Environment(Fleet.self) private var fleet
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        ForEach(Array(fleet.machines.enumerated()), id: \.element.id) { i, m in
            let reading = fleet.reading(m)
            Section("\(m.name): \(reading.text)") {
                if reading.answering == true, let apps = reading.status?.apps {
                    ForEach(apps.filter { $0.condition == .trouble }) { app in
                        Button("\(app.title): \(app.stateText)", systemImage: "exclamationmark.triangle") { show(m.id, in: fleet, openWindow) }
                    }
                    ForEach(apps.filter { $0.condition == .up && $0.link != nil }) { app in
                        Button(app.title) { if let link = app.link { NSWorkspace.shared.open(link) } }
                    }
                }
                Button("Show \(m.name)") { show(m.id, in: fleet, openWindow) }
                    .keyboardShortcut(shortcuts && i < 9 ? KeyboardShortcut(KeyEquivalent(Character("\(i + 1)"))) : nil)
            }
        }
    }
}

private struct MenuContent: View {
    @Environment(Fleet.self) private var fleet
    @Environment(\.openWindow) private var openWindow
    @Environment(\.openSettings) private var openSettings

    var body: some View {
        MachineItems()
        Divider()
        Button("Open Homebase") { show(nil, in: fleet, openWindow) }.keyboardShortcut("o")
        Button("Settings…") {
            NSApp.activate()
            openSettings()
        }
        .keyboardShortcut(",")
        Button("Quit Homebase") { NSApp.terminate(nil) }.keyboardShortcut("q")
    }
}

struct SettingsView: View {
    @AppStorage("menuBar") private var menuBar = true
    @State private var atLogin = SMAppService.mainApp.status == .enabled
    @State private var problem: String?

    var body: some View {
        Form {
            Toggle("Show Homebase in the menu bar", isOn: $menuBar)
            Text("If the menu bar is full, macOS keeps the icon behind the button that shows hidden items.")
                .font(.caption).foregroundStyle(.secondary)
            Toggle("Open at login", isOn: $atLogin)
                .onChange(of: atLogin) { _, on in setLogin(on) }
            if let problem {
                Text(problem).font(.caption).foregroundStyle(.red)
            }
            Text("Machines are added and edited in the main window's sidebar.")
                .font(.caption).foregroundStyle(.secondary)
        }
        .formStyle(.grouped)
        .frame(width: 400)
        .fixedSize()
    }

    private func setLogin(_ on: Bool) {
        guard on != (SMAppService.mainApp.status == .enabled) else { return }
        do {
            try on ? SMAppService.mainApp.register() : SMAppService.mainApp.unregister()
            problem = nil
        } catch {
            problem = error.localizedDescription
            atLogin = !on
        }
    }
}
