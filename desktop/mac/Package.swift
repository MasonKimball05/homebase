// swift-tools-version: 6.2
import PackageDescription

let package = Package(
    name: "Homebase",
    platforms: [.macOS(.v26)],
    targets: [
        // What doesn't need a window: reading /api/status, the machine list, link rules.
        .target(name: "HomebaseCore"),
        .executableTarget(name: "Homebase", dependencies: ["HomebaseCore"]),
        .testTarget(name: "HomebaseCoreTests", dependencies: ["HomebaseCore"]),
        // The dashboard's links, clicked in a real web view (no window needed).
        .testTarget(name: "HomebaseTests", dependencies: ["Homebase"]),
    ]
)
