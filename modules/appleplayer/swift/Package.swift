// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "Appleplayer",
    platforms: [.macOS(.v13)],
    products: [.library(name: "Appleplayer", type: .dynamic, targets: ["Appleplayer"])],
    dependencies: [
        .package(url: "https://github.com/kingslay/FFmpegKit.git", exact: "6.1.5"),
    ],
    targets: [
        .target(
            name: "DisplayCriteria"
        ),
        .target(name: "AudioGainAtomic"),
        .target(
            name: "KSPlayer",
            dependencies: [
                .product(name: "FFmpegKit", package: "FFmpegKit"),
                "DisplayCriteria",
                "AudioGainAtomic",
            ],
            exclude: [
                "LICENSE",
            ]
        ),
        .target(
            name: "Appleplayer",
            dependencies: [
                "KSPlayer",
            ],
            linkerSettings: [
                .linkedFramework("AVFoundation"),
                .linkedFramework("AVKit"),
                .linkedFramework("CoreMedia"),
                .linkedFramework("VideoToolbox"),
                .linkedFramework("Metal"),
                // Dead-strip unreachable FFmpegKit/KSPlayer code in release builds:
                // Go only resolves the C bridge symbols (_mygo_appleplayer_*).
                // Debug builds keep all Swift symbols exported for `swift test`.
                .unsafeFlags([
                    "-Xlinker", "-dead_strip",
                    "-Xlinker", "-exported_symbol", "-Xlinker", "_mygo_appleplayer_*",
                ], .when(configuration: .release)),
            ]
        ),
        .target(name: "PlaybackTestSupport", path: "Tests/Support"),
        .testTarget(name: "KSPlayerSecurityTests", dependencies: ["KSPlayer", "PlaybackTestSupport"], path: "Tests/Security"),
        // The bridge's numeric conversions are what keeps a non-finite
        // AVFoundation report (Double.infinity / nan) from trapping Int(_:)
        // and killing the app, so they are tested against the real symbols.
        // SwiftPM propagates a target's linkerSettings to every product that
        // links it, so the Appleplayer target's release-only
        // `-exported_symbol _mygo_appleplayer_*` also lands on this Debug test
        // bundle. That localizes the test module's symbols, and Swift Testing
        // on CommandLineTools-only hosts then discovers zero tests, so
        // `swift test` silently skips this bundle. Re-export the bundle's own
        // symbols so the tests are discovered on every toolchain.
        .testTarget(
            name: "AppleplayerSecurityTests",
            dependencies: ["Appleplayer", "PlaybackTestSupport"],
            path: "Tests/Appleplayer",
            linkerSettings: [.unsafeFlags(["-Xlinker", "-exported_symbol", "-Xlinker", "_*"])]
        ),
        .testTarget(
            name: "KSPlayerTests",
            dependencies: ["KSPlayer", "Appleplayer", "PlaybackTestSupport"],
            path: "Tests/KSPlayerTests",
            linkerSettings: [.unsafeFlags(["-Xlinker", "-exported_symbol", "-Xlinker", "_*"])]
        ),
    ],
    swiftLanguageModes: [.v5]
)
