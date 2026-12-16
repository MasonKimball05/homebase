// Draws Resources/Homebase.icns: the dashboard's icon (internal/web/static/icon.svg)
// on macOS's icon shape. Run from desktop/mac: swift scripts/make-icon.swift
import AppKit

func draw(_ px: Int) -> Data {
    let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: px, pixelsHigh: px, bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
    NSGraphicsContext.saveGraphicsState()
    NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: rep)
    let cg = NSGraphicsContext.current!.cgContext
    // Apple's grid: an 824-point tile on a 1024-point canvas.
    cg.scaleBy(x: CGFloat(px) / 1024, y: CGFloat(px) / 1024)
    let tile = CGRect(x: 100, y: 100, width: 824, height: 824)
    cg.addPath(CGPath(roundedRect: tile, cornerWidth: 185, cornerHeight: 185, transform: nil))
    cg.clip()
    let colors = [CGColor(red: 0.23, green: 0.31, blue: 0.45, alpha: 1), CGColor(red: 0.13, green: 0.18, blue: 0.28, alpha: 1)]
    cg.drawLinearGradient(CGGradient(colorsSpace: nil, colors: colors as CFArray, locations: nil)!, start: CGPoint(x: 0, y: 924), end: CGPoint(x: 0, y: 100), options: [])
    // The SVG's 32-unit drawing, upright.
    cg.translateBy(x: 100, y: 924)
    cg.scaleBy(x: 824 / 32, y: -824 / 32)
    cg.setStrokeColor(.white)
    cg.setLineWidth(2.4)
    cg.setLineCap(.round)
    cg.setLineJoin(.round)
    for line in [[(7, 15.5), (16, 8), (25, 15.5)], [(10, 13.5), (10, 24), (22, 24), (22, 13.5)], [(14, 24), (14, 19), (18, 19), (18, 24)]] as [[(Double, Double)]] {
        cg.addLines(between: line.map { CGPoint(x: $0.0, y: $0.1) })
        cg.strokePath()
    }
    NSGraphicsContext.restoreGraphicsState()
    return rep.representation(using: .png, properties: [:])!
}

let set = FileManager.default.temporaryDirectory.appending(path: "Homebase.iconset")
try? FileManager.default.removeItem(at: set)
try FileManager.default.createDirectory(at: set, withIntermediateDirectories: true)
for size in [16, 32, 128, 256, 512] {
    try draw(size).write(to: set.appending(path: "icon_\(size)x\(size).png"))
    try draw(size * 2).write(to: set.appending(path: "icon_\(size)x\(size)@2x.png"))
}
let tool = try Process.run(URL(filePath: "/usr/bin/iconutil"), arguments: ["-c", "icns", set.path(), "-o", "Resources/Homebase.icns"])
tool.waitUntilExit()
