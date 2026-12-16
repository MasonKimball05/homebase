import HomebaseCore
import Testing
import WebKit

@testable import Homebase

@MainActor @Suite(.serialized) struct PageTests {
    /// Loads some links as if homebase served them, clicks one, and returns
    /// what went to the browser and where the page is afterwards.
    private func click(_ link: String) async throws -> (outside: [String], at: String) {
        let page = Page(Machine(name: "test", url: URL(string: "http://localhost:1/")!))
        var outside: [String] = []
        page.openInBrowser = { outside.append($0.absoluteString) }
        page.view.configuration.preferences.javaScriptCanOpenWindowsAutomatically = true // a script's click, not a person's
        page.view.loadHTMLString("<title>ready</title>\(link)", baseURL: URL(string: "http://localhost:1/index.html")!)
        try await wait { page.view.title == "ready" && !page.view.isLoading }
        _ = try? await page.view.evaluateJavaScript("document.querySelector('a').click(); 1")
        try await Task.sleep(for: .milliseconds(600))
        return (outside, page.view.url?.absoluteString ?? "")
    }

    private func wait(_ done: () -> Bool) async throws {
        for _ in 0..<100 where !done() { try await Task.sleep(for: .milliseconds(50)) }
        try #require(done())
    }

    @Test func hostedAppsOpenInTheBrowser() async throws {
        // As the dashboard's cards have them.
        let r = try await click(#"<a target="_blank" rel="noopener noreferrer" href="http://localhost:19003/">Gradtrack</a>"#)
        #expect(r.outside == ["http://localhost:19003/"])
        #expect(r.at == "http://localhost:1/index.html")
    }

    @Test func otherSitesDoToo() async throws {
        let r = try await click(#"<a href="https://github.com/">GitHub</a>"#)
        #expect(r.outside == ["https://github.com/"])
        #expect(r.at == "http://localhost:1/index.html")
    }

    @Test func itsOwnPagesStay() async throws {
        #expect(try await click(#"<a href="projects.html">Projects</a>"#).outside.isEmpty)
    }

    @Test func nothingElseOpens() async throws {
        let r = try await click(#"<a href="file:///etc/hosts">x</a>"#)
        #expect(r.outside.isEmpty)
        #expect(r.at == "http://localhost:1/index.html")
    }
}
