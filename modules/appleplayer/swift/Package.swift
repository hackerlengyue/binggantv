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
        .target(
            name: "KSPlayer",
            dependencies: [
                .product(name: "FFmpegKit", package: "FFmpegKit"),
                "DisplayCriteria",
            ],
            exclude: [
                "LICENSE",
                "SwiftUI",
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
        .testTarget(name: "KSPlayerSecurityTests", dependencies: ["KSPlayer"], path: "Tests/Security"),
        // The bridge's numeric conversions are what keeps a non-finite
        // AVFoundation report (Double.infinity / nan) from trapping Int(_:)
        // and killing the app, so they are tested against the real symbols.
        .testTarget(name: "AppleplayerSecurityTests", dependencies: ["Appleplayer"], path: "Tests/Appleplayer"),
    ],
    swiftLanguageModes: [.v5]
)
