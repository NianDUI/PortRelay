import AppKit

let folder = URL(fileURLWithPath:CommandLine.arguments[1])
let resources = URL(fileURLWithPath:CommandLine.arguments[2])

// 同一套几何路径用于 Dock 和 18 pt 的菜单栏模板。
func render(_ pixels:Int, to path:URL, menu:Bool=false, filled:Bool=false, dark:Bool=false) throws {
    let image = NSBitmapImageRep(bitmapDataPlanes:nil,pixelsWide:pixels,pixelsHigh:pixels,
        bitsPerSample:8,samplesPerPixel:4,hasAlpha:true,isPlanar:false,
        colorSpaceName:.deviceRGB,bytesPerRow:0,bitsPerPixel:0)!
    NSGraphicsContext.saveGraphicsState()
    defer { NSGraphicsContext.restoreGraphicsState() }
    NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep:image)
    let ctx = NSGraphicsContext.current!.cgContext
    let scale = CGFloat(pixels)/160
    ctx.scaleBy(x:scale,y:scale)
    if !menu {
        // 与旧版 1024 px 画布的 836 px 图标边长一致。
        ctx.translateBy(x:80,y:80)
        ctx.scaleBy(x:836.0/896.0,y:836.0/896.0)
        ctx.translateBy(x:-80,y:-80)
        let tile = NSBezierPath(roundedRect:NSRect(x:10,y:10,width:140,height:140),xRadius:32,yRadius:32)
        ctx.saveGState()
        ctx.setShadow(offset:CGSize(width:0,height:-2),blur:6,color:NSColor.black.withAlphaComponent(0.2).cgColor)
        NSColor(white:dark ? 0.13 : 0.96,alpha:1).setFill()
        tile.fill()
        ctx.restoreGState()
        NSGradient(starting:NSColor(white:dark ? 0.19 : 1,alpha:1),
                   ending:NSColor(white:dark ? 0.09 : 0.93,alpha:1))!.draw(in:tile,angle:-90)
        NSColor(white:1,alpha:0.20).setStroke()
        tile.lineWidth=1
        tile.stroke()
    } else {
        ctx.translateBy(x:80,y:80)
        ctx.scaleBy(x:1.46,y:1.46)
        ctx.translateBy(x:-80,y:-80)
    }
    let ink = NSColor(white:dark ? 0.96 : 0.055,alpha:1)
    ink.set()
    let circle = NSBezierPath(ovalIn:NSRect(x:31,y:31,width:98,height:98))
    if filled {
        circle.fill()
        ctx.setBlendMode(.clear)
    } else {
        circle.lineWidth=menu ? 8 : 7
        circle.stroke()
    }
    for _ in 0..<2 {
        let path=NSBezierPath()
        path.move(to:NSPoint(x:55,y:92))
        path.line(to:NSPoint(x:105,y:92))
        path.line(to:NSPoint(x:93,y:104))
        path.lineWidth = menu ? 9 : 8
        path.lineCapStyle = .round
        path.lineJoinStyle = .round
        path.stroke()
        if !menu { NSBezierPath(ovalIn:NSRect(x:48,y:85,width:14,height:14)).fill() }
        ctx.translateBy(x:160,y:160)
        ctx.rotate(by:.pi)
    }
    try image.representation(using:.png,properties:[:])!.write(to:path)
}
for size in [16,32,128,256,512] {
    for scale in [1,2] {
        let suffix = scale == 1 ? "" : "@2x"
        try render(size*scale,to:folder.appendingPathComponent("icon_\(size)x\(size)\(suffix).png"))
    }
}
try render(1024,to:resources.appendingPathComponent("DockDark.png"),dark:true)
for filled in [true,false] {
    try render(72,to:resources.appendingPathComponent(filled ? "MenuFilled.png" : "MenuOutline.png"),menu:true,filled:filled)
}

// 复用 Dock 位图生成浏览器图标和 Windows 多尺寸图标。
if CommandLine.arguments.count > 3 {
    let shared = URL(fileURLWithPath:CommandLine.arguments[3])
    let sizes = [16, 20, 24, 32, 40, 48, 64, 128, 256]
    var directory = Data([0,0,1,0,UInt8(sizes.count),0])
    var payload = Data()
    func append32(_ value:Int) {
        var n = UInt32(value).littleEndian
        withUnsafeBytes(of:&n) { directory.append(contentsOf:$0) }
    }
    for size in sizes {
        let url = shared.appendingPathComponent("relay.png")
        try render(size,to:url)
        let png = try Data(contentsOf:url)
        let side = UInt8(truncatingIfNeeded:size)
        directory.append(contentsOf:[side,side,0,0,1,0,32,0])
        append32(png.count)
        append32(6 + sizes.count*16 + payload.count)
        payload.append(png)
    }
    directory.append(payload)
    try directory.write(to:shared.appendingPathComponent("PortRelay.ico"))
    try render(64,to:shared.appendingPathComponent("relay.png"))
    try render(64,to:shared.appendingPathComponent("relay-dark.png"),dark:true)
}
