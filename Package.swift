// swift-tools-version:6.0
import PackageDescription

let package = Package(
    name: "MiniGateway",
    platforms: [.macOS("27.0")],
    products: [.executable(name: "mg-test-net", targets: ["MGTestNet"])],
    targets: [
        .target(name: "RouterCore"),
        .executableTarget(name: "MiniGateway", dependencies: ["RouterCore"]),
        .executableTarget(name: "MiniGW", dependencies: ["RouterCore"]),  // ukaz minigw (Contents/Helpers)
        .executableTarget(name: "MGTestNet"),
        .executableTarget(name: "MGGuard"),  // minigw-guard (Contents/Helpers): crashes under an agent run go to the gateway, not the crash reporter (#195)
        .testTarget(name: "RouterCoreTests", dependencies: ["RouterCore"]),
    ],
    swiftLanguageModes: [.v5]
)
