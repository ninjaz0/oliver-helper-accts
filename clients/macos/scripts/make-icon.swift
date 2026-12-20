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

    // Refined obsidian graphite gradient matching web/favicon.svg (#1e2028 -> #111318)
    cg.saveGState()
    cg.addPath(path)
    cg.clip()
    let colors = [
        NSColor(srgbRed: 0.145, green: 0.153, blue: 0.188, alpha: 1.0).cgColor,
        NSColor(srgbRed: 0.075, green: 0.082, blue: 0.102, alpha: 1.0).cgColor
    ] as CFArray
    if let grad = CGGradient(colorsSpace: CGColorSpaceCreateDeviceRGB(), colors: colors, locations: [0.0, 1.0]) {
        cg.drawLinearGradient(
            grad,
            start: CGPoint(x: rect.midX, y: rect.maxY),
            end: CGPoint(x: rect.midX, y: rect.minY),
            options: []
        )
    }
    cg.restoreGState()

    // Subtle top hairline highlight stroke
    cg.saveGState()
    cg.addPath(path)
    cg.setStrokeColor(NSColor.white.withAlphaComponent(0.14).cgColor)
    cg.setLineWidth(max(1.0, s * 0.014))
    cg.strokePath()
    cg.restoreGState()

    // Geometric brand mark matching web/favicon.svg: white ring + cobalt blue dot
    let u = rect.width / 64.0
    let ringCenter = CGPoint(x: rect.minX + 24.0 * u, y: rect.midY)
    let ringRadius = 10.0 * u
    cg.saveGState()
    cg.setStrokeColor(NSColor.white.cgColor)
    cg.setLineWidth(6.0 * u)
    cg.addArc(center: ringCenter, radius: ringRadius, startAngle: 0, endAngle: .pi * 2, clockwise: false)
    cg.strokePath()
    cg.restoreGState()

    let dotCenter = CGPoint(x: rect.minX + 45.5 * u, y: rect.midY)
    let dotRadius = 5.5 * u
    cg.saveGState()
    cg.setFillColor(NSColor(srgbRed: 0.231, green: 0.510, blue: 0.965, alpha: 1.0).cgColor)
    cg.addArc(center: dotCenter, radius: dotRadius, startAngle: 0, endAngle: .pi * 2, clockwise: false)
    cg.fillPath()
    cg.restoreGState()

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
