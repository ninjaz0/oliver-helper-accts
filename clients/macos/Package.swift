// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "OliverACCTS",
    platforms: [
        .macOS(.v14)
    ],
    products: [
        .library(name: "OliverACCTSKit", targets: ["OliverACCTSKit"]),
        .executable(name: "OliverACCTS", targets: ["OliverACCTSApp"])
    ],
    targets: [
        .target(
            name: "OliverACCTSKit",
            path: "Sources/OliverACCTSKit"
        ),
        .executableTarget(
            name: "OliverACCTSApp",
            dependencies: ["OliverACCTSKit"],
            path: "Sources/OliverACCTSApp"
        ),
        .testTarget(
            name: "OliverACCTSKitTests",
            dependencies: ["OliverACCTSKit"],
            path: "Tests/OliverACCTSKitTests"
        )
    ]
)
