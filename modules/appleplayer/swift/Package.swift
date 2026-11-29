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
            ]
        ),
    ],
    swiftLanguageModes: [.v5]
)
