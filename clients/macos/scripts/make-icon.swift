#!/usr/bin/env swift
import AppKit
import Foundation

guard CommandLine.arguments.count >= 2 else {
    fputs("Usage: make-icon.swift <output-icns-path>\n", stderr)
    exit(2)
}

let outputPath = CommandLine.arguments[1]
let tmpDir = URL(fileURLWithPath: NSTemporaryDirectory())
    .appendingPathComponent("oliver-accts-icon-\(ProcessInfo.processInfo.processIdentifier).iconset", isDirectory: true)

try FileManager.default.createDirectory(at: tmpDir, withIntermediateDirectories: true)
defer { try? FileManager.default.removeItem(at: tmpDir) }

let sizes: [(String, Int)] = [
    ("icon_16x16.png", 16),
    ("icon_16x16@2x.png", 32),
    ("icon_32x32.png", 32),
    ("icon_32x32@2x.png", 64),
    ("icon_128x128.png", 128),
    ("icon_128x128@2x.png", 256),
    ("icon_256x256.png", 256),
    ("icon_256x256@2x.png", 512),
    ("icon_512x512.png", 512),
    ("icon_512x512@2x.png", 1024),
]

func renderIcon(size: Int) -> Data? {
    guard let rep = NSBitmapImageRep(
        bitmapDataPlanes: nil,
        pixelsWide: size,
        pixelsHigh: size,
        bitsPerSample: 8,
        samplesPerPixel: 4,
        hasAlpha: true,
        isPlanar: false,
        colorSpaceName: .deviceRGB,
        bytesPerRow: 0,
        bitsPerPixel: 0
    ) else { return nil }

    NSGraphicsContext.saveGraphicsState()
    guard let ctx = NSGraphicsContext(bitmapImageRep: rep) else { return nil }
    NSGraphicsContext.current = ctx
    let cg = ctx.cgContext
    let s = CGFloat(size)

    // macOS Big Sur+ squircle padding (~9.8% inset)
    let inset = s * 0.095
    let rect = CGRect(x: inset, y: inset, width: s - inset * 2, height: s - inset * 2)
    let radius = rect.width * 0.225
    let path = CGPath(roundedRect: rect, cornerWidth: radius, cornerHeight: radius, transform: nil)

    // Rich violet gradient matching assets/icon.svg (#7c3aed -> #5b21b6)
    cg.saveGState()
    cg.addPath(path)
    cg.clip()
    let colors = [
        NSColor(srgbRed: 0.545, green: 0.310, blue: 0.969, alpha: 1.0).cgColor,
        NSColor(srgbRed: 0.420, green: 0.165, blue: 0.855, alpha: 1.0).cgColor
    ] as CFArray
    if let grad = CGGradient(colorsSpace: CGColorSpaceCreateDeviceRGB(), colors: colors, locations: [0.0, 1.0]) {
        cg.drawLinearGradient(
            grad,
            start: CGPoint(x: rect.minX, y: rect.maxY),
            end: CGPoint(x: rect.maxX, y: rect.minY),
            options: []
        )
    }
    cg.restoreGState()

    // Subtle top highlight stroke
    cg.saveGState()
    cg.addPath(path)
    cg.setStrokeColor(NSColor.white.withAlphaComponent(0.18).cgColor)
    cg.setLineWidth(max(1.0, s * 0.012))
    cg.strokePath()
    cg.restoreGState()

    // Centered bold "OH" monogram matching assets/icon.svg
    let font = NSFont.systemFont(ofSize: rect.width * 0.42, weight: .semibold)
    let attrs: [NSAttributedString.Key: Any] = [
        .font: font,
        .foregroundColor: NSColor.white
    ]
    let str = NSAttributedString(string: "OH", attributes: attrs)
    let textSize = str.size()
    let drawPoint = CGPoint(
        x: rect.midX - textSize.width / 2,
        y: rect.midY - textSize.height / 2 + rect.height * 0.015
    )
    str.draw(at: drawPoint)

    NSGraphicsContext.restoreGraphicsState()
    return rep.representation(using: .png, properties: [:])
}

for (name, px) in sizes {
    guard let png = renderIcon(size: px) else {
        fputs("Failed to render \(name)\n", stderr)
        exit(1)
    }
    try png.write(to: tmpDir.appendingPathComponent(name))
}

let iconutil = Process()
iconutil.executableURL = URL(fileURLWithPath: "/usr/bin/iconutil")
iconutil.arguments = ["-c", "icns", tmpDir.path, "-o", outputPath]
try iconutil.run()
iconutil.waitUntilExit()
if iconutil.terminationStatus != 0 {
    fputs("iconutil failed with status \(iconutil.terminationStatus)\n", stderr)
    exit(iconutil.terminationStatus)
}
