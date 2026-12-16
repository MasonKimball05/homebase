import HomebaseCore
import SwiftUI
import WebKit

/// One web view per machine, kept while the app runs, so switching between
/// machines doesn't reload the page or lose your place in it.
@MainActor
final class Dashboards {
    static let shared = Dashboards()
    private var pages: [Machine.ID: Page] = [:]

    func page(_ m: Machine) -> Page {
        if let page = pages[m.id] { return page }
        let page = Page(m)
        pages[m.id] = page
        return page
    }

    func forget(_ id: Machine.ID) { pages[id] = nil }
}

/// A machine's dashboard, with what a bare web view leaves out: confirm()
/// and alert() as sheets, and links to anything else going to the browser.
@MainActor @Observable
final class Page: NSObject, WKNavigationDelegate, WKUIDelegate {
    let machine: Machine
    @ObservationIgnored let view: WKWebView
    private(set) var canGoBack = false
    @ObservationIgnored private var watch: NSKeyValueObservation?
    @ObservationIgnored var openInBrowser: (URL) -> Void = { NSWorkspace.shared.open($0) } // (tests swap it)

    init(_ machine: Machine) {
        self.machine = machine
        view = WKWebView()
        super.init()
        view.navigationDelegate = self
        view.uiDelegate = self
        view.allowsBackForwardNavigationGestures = true
        view.underPageBackgroundColor = .windowBackgroundColor
        watch = view.observe(\.canGoBack) { [weak self] view, _ in
            MainActor.assumeIsolated { self?.canGoBack = view.canGoBack }
        }
        load()
    }

    /// Loads afresh: where you were, or the front page.
    func load() {
        if view.url == nil { view.load(URLRequest(url: machine.url)) } else { view.reload() }
    }

    func back() { view.goBack() }

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction) async -> WKNavigationActionPolicy {
        guard let url = action.request.url else { return .cancel }
        if action.targetFrame != nil, machine.owns(url) { return .allow }
        openOutside(url)
        return .cancel
    }

    private func openOutside(_ url: URL) {
        if ["http", "https"].contains(url.scheme?.lowercased()) { openInBrowser(url) }
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) { webView.reload() }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo) async -> Bool {
        await ask(message, buttons: ["OK", "Cancel"])
    }

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo) async {
        _ = await ask(message, buttons: ["OK"])
    }

    private func ask(_ message: String, buttons: [String]) async -> Bool {
        // The first line is the question; the rest, if any, explains it.
        let parts = message.split(separator: "\n", maxSplits: 1, omittingEmptySubsequences: true)
        let alert = NSAlert()
        alert.messageText = parts.first.map(String.init) ?? machine.name
        alert.informativeText = parts.count > 1 ? parts[1].trimmingCharacters(in: .newlines) : ""
        for b in buttons { alert.addButton(withTitle: b) }
        guard let window = view.window else { return false }
        return await alert.beginSheetModal(for: window) == .alertFirstButtonReturn
    }
}

/// Puts a page's web view on screen. SwiftUI can have two of these for a
/// moment, the one leaving and the one arriving, and they share the one web
/// view. The newest takes it, once; if a later update of the leaving one could
/// take it back, the page would vanish along with it.
struct DashboardView: NSViewRepresentable {
    let page: Page

    final class Holder: NSView {
        private let web: NSView

        init(_ web: NSView) {
            self.web = web
            super.init(frame: .zero)
            take()
        }

        required init?(coder: NSCoder) { nil }

        private func take() {
            web.removeFromSuperview()
            web.frame = bounds
            web.autoresizingMask = [.width, .height]
            addSubview(web)
        }

        /// Back on screen with nobody else showing it: it's ours again.
        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            if window != nil, web.superview !== self, web.window == nil { take() }
        }
    }

    func makeNSView(context: Context) -> Holder { Holder(page.view) }
    func updateNSView(_ holder: Holder, context: Context) {}
}
