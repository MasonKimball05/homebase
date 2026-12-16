import Foundation
import Testing

@testable import HomebaseCore

@Suite struct StatusTests {
    // Cut down from a real one, with fields this app doesn't know.
    let json = """
        {"host":"arkans-pc1","uptime_seconds":9,"extra":{"monitor":{"disks":[]}},"apps":[
          {"name":"sentinel","title":"go-sentinel","url":"http://arkans-pc1:8484/","state":"running","pid":4,"restarts":0,"health":{"ok":true,"latency_ms":3,"checked_at":"2026-12-14T03:50:51.329216633Z"},"autostart":true},
          {"name":"shelf","title":"Shelf (media)","state":"running","health":{"ok":false,"latency_ms":0},"restarts":0},
          {"name":"ollama","title":"Ollama","state":"external","external_ok":true,"restarts":0},
          {"name":"old","title":"Old copy","state":"external","restarts":0},
          {"name":"bot","title":"Bot","state":"backoff","restarts":4},
          {"name":"tally","title":"Tally","state":"stopped","restarts":0}]}
        """

    @Test func readsARealStatus() throws {
        let status = try Status.decode(Data(json.utf8))
        #expect(status.host == "arkans-pc1")
        #expect(status.apps.map(\.condition) == [.up, .trouble, .up, .off, .trouble, .off])
        #expect(status.summary == "2 of 6 running, 2 in trouble")
        #expect(status.apps[1].stateText == "Not answering")
    }

    @Test func refusesSomethingElse() {
        #expect(throws: (any Error).self) { try Status.decode(Data("<html>router login</html>".utf8)) }
    }

    @Test func standingByIsNotDown() throws {
        let s = try Status.decode(Data(#"{"host":"mac","apps":[{"name":"a","title":"A","state":"stopped","standby":true}]}"#.utf8))
        #expect(s.summary == "Standing by for 1 app")
        #expect(s.apps[0].stateText == "Standing by")
        #expect(s.apps[0].condition == .off)
        let mixed = Status(host: "mac", apps: s.apps + [HostedApp(name: "b", title: "B", state: "running")])
        #expect(mixed.summary == "1 of 1 running")
        let clash = HostedApp(name: "a", title: "A", state: "stopped", standby: true, attention: "Changed in two places")
        #expect(clash.condition == .trouble)
        #expect(clash.stateText == "Changed in two places")
    }

    @Test func onlyOpensWebAddresses() {
        func link(_ s: String?) -> URL? { HostedApp(name: "a", title: "A", url: s, state: "running").link }
        #expect(link("http://mini:8484/") != nil)
        #expect(link("file:///etc/passwd") == nil)
        #expect(link("x-apple.systempreferences:") == nil)
        #expect(link(nil) == nil)
    }
}

@Suite struct MachineTests {
    @Test(arguments: [
        ("mini", "http://mini:8090/"),
        ("  mini:9000 ", "http://mini:9000/"),
        ("100.93.232.0", "http://100.93.232.0:8090/"),
        ("http://mini:8090/projects.html?x=1#y", "http://mini:8090/"),
        ("https://mini.tail1234.ts.net", "https://mini.tail1234.ts.net/"),
    ])
    func readsAddresses(typed: String, want: String) {
        #expect(Machine.address(typed)?.absoluteString == want)
    }

    @Test(arguments: ["", "my pc", "ftp://mini", "http://", "file:///x"])
    func refusesNonsense(typed: String) {
        #expect(Machine.address(typed) == nil)
    }

    @Test func knowsItsOwnPages() {
        let m = Machine(name: "mini", url: URL(string: "http://mini:8090/")!)
        #expect(m.owns(URL(string: "http://MINI:8090/projects.html")!))
        #expect(!m.owns(URL(string: "http://mini:8484/")!))
        #expect(!m.owns(URL(string: "https://mini:8090/")!))
        #expect(!m.owns(URL(string: "http://mini.evil.com:8090/")!))
    }

    @Test func keepsTheList() {
        let list = [Machine(name: "mini", url: URL(string: "http://mini:8090/")!)]
        #expect(MachineList.read(MachineList.write(list)) == list)
        #expect(MachineList.read(nil) == MachineList.first)
        #expect(MachineList.read("junk") == MachineList.first)
        #expect(MachineList.read("[]").isEmpty) // you removed them all: that's respected
    }
}
