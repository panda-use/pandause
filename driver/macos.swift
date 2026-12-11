import Foundation
import AppKit
import ApplicationServices
import CoreGraphics
import ImageIO
import ScreenCaptureKit
import UniformTypeIdentifiers
import Vision

@_silgen_name("_AXUIElementGetWindow")
func _AXUIElementGetWindow(_ element: AXUIElement, _ windowID: UnsafeMutablePointer<CGWindowID>) -> AXError

struct RectOut: Codable {
    var x: Double
    var y: Double
    var w: Double
    var h: Double
}

struct ElementOut: Codable {
    var role: String
    var label: String
    var locator: String
    var value: String
    var actions: [String]
    var bounds: RectOut
    var context: String?
}

struct ScreenOut: Codable {
    var app: String
    var window: String
    var title: String
    var overlay: Bool
    var canvas: Bool
    var elements: [ElementOut]
    var text: [String]
    var image_b64: String?
    var error: String?
    var dhash: String?
}

struct RequestIn: Codable {
    var op: String
    var app: String?
    var want_image: Bool?
    var background: Bool?
    var kind: String?
    var locator: String?
    var input: String?
    var to_locator: String?
    var x: Double?
    var y: Double?
    var to_x: Double?
    var to_y: Double?
    var delta_y: Int?
}

let nsApp = NSApplication.shared
nsApp.setActivationPolicy(.prohibited)
_ = CGMainDisplayID()

var enabledPIDs = Set<pid_t>()
var cachedElements = [String: AXUIElement]()
var cachedFrames = [String: CGRect]()
var lastWindowFrame = CGRect(x: 0, y: 0, width: 1280, height: 800)
var lastPID: pid_t = 0
var lastWindow: AXUIElement?
var lastSheet: AXUIElement?
var lastAXFrame: CGRect?
var lastSparse = false

let batchAttrs: [CFString] = [
    kAXRoleAttribute as CFString,
    kAXSubroleAttribute as CFString,
    kAXTitleAttribute as CFString,
    kAXDescriptionAttribute as CFString,
    kAXPlaceholderValueAttribute as CFString,
    kAXIdentifierAttribute as CFString,
    kAXHelpAttribute as CFString,
    kAXValueAttribute as CFString,
    kAXEnabledAttribute as CFString,
    kAXSelectedAttribute as CFString,
    kAXExpandedAttribute as CFString,
    kAXPositionAttribute as CFString,
    kAXSizeAttribute as CFString,
    kAXChildrenAttribute as CFString
]

let keyMap: [String: CGKeyCode] = [
    "return": 36, "enter": 36, "tab": 48, "space": 49, "delete": 51, "backspace": 51,
    "escape": 53, "esc": 53, "left": 123, "right": 124, "down": 125, "up": 126,
    "0": 29, "1": 18, "2": 19, "3": 20, "4": 21, "5": 23, "6": 22, "7": 26, "8": 28, "9": 25,
    "a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9,
    "b": 11, "q": 12, "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "o": 31, "u": 32,
    "i": 34, "p": 35, "l": 37, "j": 38, "k": 40, "n": 45, "m": 46
]

func findApp(_ query: String) -> NSRunningApplication? {
    let q = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    if q.isEmpty { return NSWorkspace.shared.frontmostApplication }
    let apps = NSWorkspace.shared.runningApplications
    if let exact = apps.first(where: { ($0.bundleIdentifier?.lowercased() == q) || ($0.localizedName?.lowercased() == q) }) {
        return exact
    }
    return apps.first(where: { ($0.bundleIdentifier?.lowercased().contains(q) ?? false) || ($0.localizedName?.lowercased().contains(q) ?? false) })
}

func launchOrFind(_ query: String, background: Bool? = nil) -> NSRunningApplication? {
    if let app = findApp(query) { return app }
    if background == true { return nil }
    guard !query.isEmpty else { return NSWorkspace.shared.frontmostApplication }
    let candidates = [
        "/Applications/\(query).app",
        "/System/Applications/\(query).app",
        "/System/Applications/Utilities/\(query).app"
    ].map { URL(fileURLWithPath: $0) }
    let fallback = candidates.first(where: { FileManager.default.fileExists(atPath: $0.path) })
    if let url = NSWorkspace.shared.urlForApplication(withBundleIdentifier: query) ?? fallback {
        let sem = DispatchSemaphore(value: 0)
        NSWorkspace.shared.openApplication(at: url, configuration: NSWorkspace.OpenConfiguration()) { _, _ in sem.signal() }
        _ = sem.wait(timeout: .now() + 4)
        Thread.sleep(forTimeInterval: 0.3)
        return findApp(query)
    }
    return nil
}

func enableAXIfNeeded(_ appEl: AXUIElement, pid: pid_t) {
    if enabledPIDs.contains(pid) { return }
    enabledPIDs.insert(pid)
    AXUIElementSetMessagingTimeout(appEl, 1.5)
    AXUIElementSetAttributeValue(appEl, "AXManualAccessibility" as CFString, kCFBooleanTrue)
    AXUIElementSetAttributeValue(appEl, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
}

func copyAttr(_ el: AXUIElement, _ attr: CFString) -> AnyObject? {
    var val: AnyObject?
    if AXUIElementCopyAttributeValue(el, attr, &val) == .success { return val }
    return nil
}

func copyBatch(_ el: AXUIElement) -> [AnyObject?] {
    var arr: CFArray?
    if AXUIElementCopyMultipleAttributeValues(el, batchAttrs as CFArray, AXCopyMultipleAttributeOptions(rawValue: 0), &arr) == .success,
       let list = arr as? [AnyObject] {
        return list.map { $0 }
    }
    return batchAttrs.map { copyAttr(el, $0) }
}

func axPoint(_ v: AnyObject?) -> CGPoint? {
    guard let v = v, CFGetTypeID(v) == AXValueGetTypeID() else { return nil }
    var p = CGPoint.zero
    return AXValueGetValue(v as! AXValue, .cgPoint, &p) ? p : nil
}

func axSize(_ v: AnyObject?) -> CGSize? {
    guard let v = v, CFGetTypeID(v) == AXValueGetTypeID() else { return nil }
    var s = CGSize.zero
    return AXValueGetValue(v as! AXValue, .cgSize, &s) ? s : nil
}

func axActions(_ el: AXUIElement) -> [String] {
    var names: CFArray?
    if AXUIElementCopyActionNames(el, &names) == .success, let list = names as? [String] { return list }
    return []
}

func shortRole(_ r: String) -> String {
    switch r {
    case "AXButton": return "button"
    case "AXCheckBox": return "checkbox"
    case "AXRadioButton": return "radio"
    case "AXPopUpButton", "AXComboBox", "AXMenuButton": return "combobox"
    case "AXTextField", "AXTextArea", "AXSearchField": return "textbox"
    case "AXLink": return "link"
    case "AXTab", "AXTabGroup": return "tab"
    case "AXMenuItem": return "menuitem"
    case "AXSlider": return "slider"
    case "AXScrollArea": return "scrollarea"
    case "AXSwitch": return "switch"
    case "AXRow", "AXCell": return "listitem"
    default: return r.hasPrefix("AX") ? String(r.dropFirst(2)).lowercased() : r.lowercased()
    }
}

func cleanText(_ s: String?) -> String {
    guard let s = s else { return "" }
    return s.replacingOccurrences(of: "\\s+", with: " ", options: .regularExpression).trimmingCharacters(in: .whitespacesAndNewlines)
}

func mapActions(_ raw: [String], role: String) -> [String] {
    var out = [String]()
    if role == "textbox" { out.append("type") }
    if raw.contains("AXPress") || raw.contains("AXConfirm") || raw.contains("AXShowMenu") || role == "button" || role == "link" || role == "checkbox" || role == "radio" || role == "switch" || role == "menuitem" || role == "tab" {
        if !out.contains("click") { out.append("click") }
    }
    if role == "scrollarea" { out.append("scroll") }
    return out
}

func pngFromCGImage(_ img: CGImage) -> Data? {
    let data = NSMutableData()
    guard let dest = CGImageDestinationCreateWithData(data, UTType.png.identifier as CFString, 1, nil) else { return nil }
    CGImageDestinationAddImage(dest, img, nil)
    CGImageDestinationFinalize(dest)
    return data as Data
}

func dHash(_ img: CGImage) -> String? {
    let w = img.width, h = img.height, size = img.bitsPerPixel / 8
    guard w >= 17, h >= 16, img.bitsPerComponent == 8, size == 3 || size == 4,
          img.colorSpace?.model == .rgb, let data = img.dataProvider?.data,
          CFDataGetLength(data) >= img.bytesPerRow * h, let pixels = CFDataGetBytePtr(data) else { return nil }
    defer { withExtendedLifetime(data) {} }
    let first = img.alphaInfo == .premultipliedFirst || img.alphaInfo == .first || img.alphaInfo == .noneSkipFirst
    let little = img.bitmapInfo.contains(.byteOrder32Little)
    let step = little ? -1 : 1
    let red = (little ? size - 1 : 0) + (first ? step : 0)
    let alpha = first == little ? size - 1 : 0
    let premultiplied = img.alphaInfo == .premultipliedFirst || img.alphaInfo == .premultipliedLast
    let hasAlpha = premultiplied || img.alphaInfo == .first || img.alphaInfo == .last
    var raw = [UInt8](repeating: 0, count: 32)
    for row in 0..<16 {
        let y0 = row * h / 16, y1 = (row + 1) * h / 16
        var previous = 0
        for col in 0..<17 {
            let x0 = col * w / 17, x1 = (col + 1) * w / 17
            var sum = 0, count = 0
            for y in stride(from: y0, to: y1, by: max(1, (y1 - y0) / 4)) {
                for x in stride(from: x0, to: x1, by: max(1, (x1 - x0) / 4)) {
                    let p = pixels + y * img.bytesPerRow + x * size
                    let a = hasAlpha ? Int(p[alpha]) : 255
                    func channel(_ offset: Int) -> Int {
                        let c = Int(p[offset])
                        if a == 255 { return c * 257 }
                        if a == 0 { return 0 }
                        return (premultiplied ? (c * 255 + a / 2) / a : c) * 257 * a / 255
                    }
                    sum += (channel(red) * 299 + channel(red + step) * 587 + channel(red + 2 * step) * 114) >> 18
                    count += 1
                }
            }
            let current = sum / count
            if previous > current {
                let bit = row * 16 + col - 1
                raw[bit / 8] |= 1 << (bit % 8)
            }
            previous = current
        }
    }
    return raw.map { String(format: "%02x", $0) }.joined()
}

func fallbackCaptureWindow(_ winID: CGWindowID) -> (CGImage?, Data?) {
    guard winID != 0 else { return (nil, nil) }
    let tmp = URL(fileURLWithPath: NSTemporaryDirectory()).appendingPathComponent("\(UUID()).png")
    defer { try? FileManager.default.removeItem(at: tmp) }
    let proc = Process()
    proc.executableURL = URL(fileURLWithPath: "/usr/sbin/screencapture")
    proc.arguments = ["-x", "-o", "-l", String(winID), tmp.path]
    proc.standardOutput = Pipe()
    proc.standardError = Pipe()
    guard (try? proc.run()) != nil else { return (nil, nil) }
    proc.waitUntilExit()
    guard proc.terminationStatus == 0, let data = try? Data(contentsOf: tmp), !data.isEmpty else { return (nil, nil) }
    guard let src = CGImageSourceCreateWithData(data as CFData, nil), let img = CGImageSourceCreateImageAtIndex(src, 0, nil) else {
        return (nil, data)
    }
    return (img, data)
}

func captureWindow(_ winID: CGWindowID, pid: pid_t, needPNG: Bool) -> (CGImage?, Data?, CGRect?) {
    var captured: CGImage?
    var scFrame: CGRect?
    var done = false
    Task {
        defer { done = true }
        guard let content = try? await SCShareableContent.excludingDesktopWindows(true, onScreenWindowsOnly: true) else { return }
        let target = content.windows.first {
            $0.owningApplication?.processID == pid && (winID == 0 ? $0.frame.width > 80 && $0.frame.height > 80 : $0.windowID == winID)
        }
        guard let win = target, win.frame.width > 0, win.frame.height > 0 else { return }
        scFrame = win.frame
        let filter = SCContentFilter(desktopIndependentWindow: win)
        let cfg = SCStreamConfiguration()
        let scale = min(2.0, 1280.0 / max(1.0, Double(win.frame.width)))
        cfg.width = max(1, Int(Double(win.frame.width) * scale))
        cfg.height = max(1, Int(Double(win.frame.height) * scale))
        cfg.showsCursor = false
        cfg.ignoreShadowsSingleWindow = true
        captured = try? await SCScreenshotManager.captureImage(contentFilter: filter, configuration: cfg)
    }
    let deadline = Date().addingTimeInterval(1.5)
    while !done && Date() < deadline {
        RunLoop.main.run(mode: .default, before: Date().addingTimeInterval(0.005))
    }
    if let img = captured {
        return (img, needPNG ? pngFromCGImage(img) : nil, scFrame)
    }
    let (img, data) = fallbackCaptureWindow(winID)
    return (img, data, scFrame)
}

func ocrKeypoints(_ img: CGImage, winFrame: CGRect, hidden: [CGRect]) -> ([ElementOut], [String]) {
    let req = VNRecognizeTextRequest()
    req.recognitionLevel = .fast
    req.usesLanguageCorrection = false
    let handler = VNImageRequestHandler(cgImage: img, options: [:])
    try? handler.perform([req])
    var items = [(box: CGRect, label: String)]()
    for obs in (req.results ?? []) {
        guard let cand = obs.topCandidates(1).first else { continue }
        let label = cleanText(cand.string)
        if label.isEmpty { continue }
        let bb = obs.boundingBox
        let box = CGRect(x: bb.minX, y: 1 - bb.maxY, width: bb.width, height: bb.height)
        if box.minY < 0.045 || hidden.contains(where: { $0.intersects(box) }) { continue }
        items.append((box, label))
    }
    items.sort { $0.box.minY < $1.box.minY }
    var lines = [(box: CGRect, labels: [(box: CGRect, label: String)])]()
    for item in items {
        if let last = lines.last, last.box.maxY > item.box.midY {
            let i = lines.count - 1
            lines[i].box = last.box.union(item.box)
            lines[i].labels.append(item)
        } else {
            lines.append((item.box, [item]))
        }
    }
    var els = [ElementOut]()
    var texts = [String]()
    var seenLoc = [String: Int]()
    var start = 0
    for i in lines.indices {
        let line = lines[i]
        for (box, label) in line.labels.sorted(by: { $0.box.minX < $1.box.minX }) {
            texts.append(String(label.prefix(200)))
            let zone = "\(Int(box.minX * 3))_\(Int(box.minY * 3))"
            let baseLoc = "ocr:\(label.prefix(40).lowercased())@\(zone)"
            let count = (seenLoc[baseLoc] ?? 0) + 1
            seenLoc[baseLoc] = count
            let loc = count == 1 ? baseLoc : "\(baseLoc)#\(count)"
            let rect = RectOut(x: box.minX, y: box.minY, w: box.width, h: box.height)
            cachedFrames[loc] = CGRect(x: winFrame.minX + box.minX * winFrame.width, y: winFrame.minY + box.minY * winFrame.height,
                                       width: box.width * winFrame.width, height: box.height * winFrame.height)
            els.append(ElementOut(role: "ocr", label: String(label.prefix(120)), locator: loc, value: "", actions: ["click"], bounds: rect))
        }
        if i + 1 < lines.count {
            let next = lines[i + 1]
            let gap = next.box.minY - line.box.maxY
            if gap < min(0.018, line.box.height) && next.box.maxY - els[start].bounds.y < 0.14 &&
                abs(next.box.minX - line.box.minX) < 0.08 && min(next.labels.count, line.labels.count) == 1 {
                continue
            }
        }
        if els.count - start > 1 {
            let context = String(texts[start...].joined(separator: " ").prefix(240))
            for idx in start..<els.count { els[idx].context = context }
        }
        start = els.count
    }
    return (els, texts)
}

func primaryWindow(_ appEl: AXUIElement) -> AXUIElement? {
    if let w = copyAttr(appEl, kAXFocusedWindowAttribute as CFString) {
        return (w as! AXUIElement)
    }
    return (copyAttr(appEl, kAXWindowsAttribute as CFString) as? [AXUIElement])?.first
}

func frameOf(_ el: AXUIElement) -> CGRect? {
    guard let origin = axPoint(copyAttr(el, kAXPositionAttribute as CFString)),
          let size = axSize(copyAttr(el, kAXSizeAttribute as CFString)), size.width > 0, size.height > 0 else { return nil }
    return CGRect(origin: origin, size: size)
}

func screenshot(_ req: RequestIn) -> [String: String] {
    guard let app = launchOrFind(req.app ?? "", background: req.background) else {
        return ["error": "application not found: \(req.app ?? "")"]
    }
    let pid = app.processIdentifier
    var winID: CGWindowID = 0
    if AXIsProcessTrusted() {
        let appEl = AXUIElementCreateApplication(pid)
        AXUIElementSetMessagingTimeout(appEl, 1.5)
        if let win = primaryWindow(appEl) {
            _ = _AXUIElementGetWindow(win, &winID)
        }
    }
    let (cgImg, pngData, _) = captureWindow(winID, pid: pid, needPNG: true)
    if let data = pngData ?? cgImg.flatMap(pngFromCGImage) {
        return ["image_b64": data.base64EncodedString()]
    }
    if !CGPreflightScreenCaptureAccess() {
        return ["error": "macOS Screen Recording permission required: grant access in System Settings > Privacy & Security > Screen & System Audio Recording"]
    }
    let appName = app.bundleIdentifier ?? app.localizedName ?? (req.app ?? "")
    return ["error": "no window for \(appName)"]
}

func observe(_ req: RequestIn) -> ScreenOut {
    guard AXIsProcessTrusted() else {
        return ScreenOut(app: req.app ?? "", window: "", title: "", overlay: false, canvas: false, elements: [], text: [], image_b64: nil, error: "macOS Accessibility permission required: grant access in System Settings > Privacy & Security > Accessibility")
    }
    guard let app = launchOrFind(req.app ?? "", background: req.background) else {
        return ScreenOut(app: req.app ?? "", window: "", title: "", overlay: false, canvas: false, elements: [], text: [], image_b64: nil, error: "application not found: \(req.app ?? "")")
    }
    let pid = app.processIdentifier
    lastPID = pid
    let appName = app.bundleIdentifier ?? app.localizedName ?? (req.app ?? "")
    let appEl = AXUIElementCreateApplication(pid)
    enableAXIfNeeded(appEl, pid: pid)

    guard let window = primaryWindow(appEl) else {
        return ScreenOut(app: appName, window: "", title: "", overlay: false, canvas: false, elements: [], text: [], image_b64: nil, error: "no window for \(appName)")
    }

    lastWindow = window
    lastSheet = (copyAttr(window, "AXSheets" as CFString) as? [AXUIElement])?.last
    var scope = window
    var overlay = false
    if let sheet = lastSheet {
        scope = sheet
        overlay = true
    } else if let sub = copyAttr(window, kAXSubroleAttribute as CFString) as? String, sub == "AXDialog" || sub == "AXSystemDialog" || sub == "AXSheet" {
        overlay = true
    }

    let title = cleanText(copyAttr(scope, kAXTitleAttribute as CFString) as? String ?? copyAttr(window, kAXTitleAttribute as CFString) as? String)
    var winID: CGWindowID = 0
    _ = _AXUIElementGetWindow(window, &winID)
    lastAXFrame = frameOf(window)
    let winFrame = lastAXFrame ?? CGRect(x: 0, y: 0, width: 1280, height: 800)
    lastWindowFrame = winFrame

    cachedElements.removeAll()
    cachedFrames.removeAll()
    var elements = [ElementOut]()
    var texts = [String]()
    var visited = 0
    var hasSecureInput = false
    let maxNodes = 1200
    let maxDepth = 20

    func walk(_ el: AXUIElement, depth: Int, path: String, sibling: Int) {
        if depth > maxDepth || visited >= maxNodes { return }
        visited += 1
        let vals = copyBatch(el)
        let rawRole = (vals[0] as? String) ?? ""
        if rawRole.isEmpty { return }
        let subrole = (vals[1] as? String) ?? ""
        if subrole == "AXSecureTextField" { hasSecureInput = true }
        let axTitle = cleanText(vals[2] as? String)
        let axDesc = cleanText(vals[3] as? String)
        let axPh = cleanText(vals[4] as? String)
        let axID = cleanText(vals[5] as? String)
        let axHelp = cleanText(vals[6] as? String)
        let valStr: String = {
            if subrole == "AXSecureTextField" { return "" }
            if let s = vals[7] as? String { return cleanText(s) }
            if let n = vals[7] as? NSNumber { return n.stringValue }
            return ""
        }()
        let enabled = (vals[8] as? Bool) ?? true
        let selected = (vals[9] as? Bool) ?? false
        let expanded = (vals[10] as? Bool) ?? false
        let pos = axPoint(vals[11])
        let size = axSize(vals[12])
        let children = (vals[13] as? [AXUIElement]) ?? []

        let role = shortRole(subrole == "AXSwitch" ? "AXSwitch" : rawRole)
        let label = [axTitle, axDesc, axPh, axHelp].first(where: { !$0.isEmpty }) ?? ""

        let first = elements.count, textStart = texts.count
        let row = rawRole == "AXRow" || rawRole == "AXCell"
        if rawRole == "AXStaticText" || row {
            let t = row || valStr.isEmpty ? label : valStr
            if !t.isEmpty { texts.append(String(t.prefix(200))) }
        }

        let seg = axID.isEmpty ? (label.isEmpty ? "\(rawRole)#\(sibling)" : "\(rawRole)[\(label.prefix(40))]") : "id:\(axID)"
        var nextPath = axID.isEmpty ? (path.isEmpty ? seg : "\(path)>\(seg)") : seg

        let rawActs = axActions(el)
        let acts = mapActions(rawActs, role: role)
        let isActionable = !acts.isEmpty && role != "window" && role != "application" && role != "group" && role != "splitgroup"

        if isActionable {
            let base = nextPath
            var count = 1
            while cachedElements[nextPath] != nil {
                count += 1
                nextPath = "\(base)#\(count)"
            }
            var states = [String]()
            if !enabled { states.append("disabled") }
            if selected { states.append("selected") }
            if expanded { states.append("expanded") }
            if (role == "checkbox" || role == "switch" || role == "radio") && (valStr == "1" || valStr == "true") { states.append("checked") }
            if subrole == "AXSecureTextField" { states.append("masked sensitive") }
            if role == "textbox" && !valStr.isEmpty { states.append("filled") }
            var rect = RectOut(x: 0, y: 0, w: 0, h: 0)
            if let p = pos, let s = size, s.width > 0, s.height > 0 {
                let f = CGRect(origin: p, size: s)
                cachedFrames[nextPath] = f
                rect = RectOut(
                    x: max(0, min(1, Double((p.x - winFrame.origin.x) / winFrame.width))),
                    y: max(0, min(1, Double((p.y - winFrame.origin.y) / winFrame.height))),
                    w: max(0, min(1, Double(s.width / winFrame.width))),
                    h: max(0, min(1, Double(s.height / winFrame.height)))
                )
            }
            cachedElements[nextPath] = el
            elements.append(ElementOut(
                role: role,
                label: String(label.prefix(120)),
                locator: nextPath,
                value: states.joined(separator: " "),
                actions: acts,
                bounds: rect
            ))
        }

        if role == "textbox" { return }
        let collapsed = (rawRole == "AXGroup" || rawRole == "AXScrollArea") && axID.isEmpty && label.isEmpty
        for (idx, child) in children.enumerated() {
            walk(child, depth: collapsed ? depth : depth + 1, path: collapsed ? path : nextPath, sibling: idx)
        }
        if row && textStart < texts.count && !elements[first...].contains(where: { $0.value.contains("sensitive") }) {
            let context = String(texts[textStart...].joined(separator: " ").prefix(240))
            for idx in first..<elements.count where context != elements[idx].label {
                elements[idx].context = context
            }
        }
    }

    walk(scope, depth: 0, path: "", sibling: 0)
    if texts.count > 250 { texts.removeSubrange(250...) }

    var imgB64: String? = nil
    var dhash: String?
    let contentCount = elements.filter { $0.bounds.y >= 0.06 && $0.bounds.h > 0 }.count
    let sparse = contentCount < 3
    lastSparse = sparse
    let wantImage = req.want_image ?? false
    if wantImage || sparse {
        let (initImg, initPNG, scFrame) = captureWindow(winID, pid: pid, needPNG: wantImage && !sparse)
        var cgImg = initImg
        var pngData = initPNG
        if let f = scFrame, f.width > 0, f.height > 0 {
            lastWindowFrame = f
        }
        if sparse, !hasSecureInput, let img = cgImg {
            let hidden = elements.filter { $0.role == "textbox" }.map { CGRect(x: $0.bounds.x, y: $0.bounds.y, width: $0.bounds.w, height: $0.bounds.h) }
            var (ocrEls, ocrTexts) = ocrKeypoints(img, winFrame: lastWindowFrame, hidden: hidden)
            for _ in 0..<2 where ocrEls.isEmpty {
                Thread.sleep(forTimeInterval: 0.35)
                let (nextImg, nextPNG, nextFrame) = captureWindow(winID, pid: pid, needPNG: false)
                if let f = nextFrame, f.width > 0, f.height > 0 {
                    lastWindowFrame = f
                }
                guard let nextImg = nextImg else { continue }
                cgImg = nextImg
                pngData = nextPNG
                (ocrEls, ocrTexts) = ocrKeypoints(nextImg, winFrame: lastWindowFrame, hidden: hidden)
            }
            elements.append(contentsOf: ocrEls)
            if texts.isEmpty { texts = ocrTexts }
        }
        dhash = cgImg.flatMap(dHash)
        if wantImage, let data = pngData ?? cgImg.flatMap(pngFromCGImage) {
            imgB64 = data.base64EncodedString()
        } else if wantImage && !CGPreflightScreenCaptureAccess() {
            return ScreenOut(app: appName, window: String(winID), title: title, overlay: overlay, canvas: sparse, elements: elements, text: texts, image_b64: nil, error: "macOS Screen Recording permission required: grant access in System Settings > Privacy & Security > Screen & System Audio Recording")
        }
    }
    return ScreenOut(app: appName, window: String(winID), title: title, overlay: overlay, canvas: sparse, elements: elements, text: texts, image_b64: imgB64, error: nil, dhash: dhash)
}

func restoreCursor(_ saved: CGPoint?) {
    guard let p = saved else { return }
    CGWarpMouseCursorPosition(p)
    CGAssociateMouseAndMouseCursorPosition(1)
}

func windowCurrent(_ app: AXUIElement) -> Bool {
    guard let win = primaryWindow(app), win == lastWindow, frameOf(win) == lastAXFrame else { return false }
    return (copyAttr(win, "AXSheets" as CFString) as? [AXUIElement])?.last == lastSheet
}

func focusApp(_ app: AXUIElement) -> Bool {
    guard let win = lastWindow else { return false }
    NSRunningApplication(processIdentifier: lastPID)?.activate()
    AXUIElementSetAttributeValue(app, kAXFrontmostAttribute as CFString, kCFBooleanTrue)
    AXUIElementPerformAction(win, kAXRaiseAction as CFString)
    Thread.sleep(forTimeInterval: 0.05)
    return copyAttr(app, kAXFrontmostAttribute as CFString) as? Bool == true && windowCurrent(app)
}

func pointFor(_ locator: String?, _ x: Double?, _ y: Double?) -> CGPoint? {
    if let loc = locator, !loc.isEmpty && !loc.hasPrefix("pt:") {
        guard let f = cachedFrames[loc] else { return nil }
        if let el = cachedElements[loc], frameOf(el) != f { return nil }
        return CGPoint(x: f.midX, y: f.midY)
    }
    guard let x, let y, x > 0 || y > 0, (0...1).contains(x), (0...1).contains(y) else { return nil }
    return CGPoint(x: lastWindowFrame.origin.x + x * lastWindowFrame.width, y: lastWindowFrame.origin.y + y * lastWindowFrame.height)
}

func postClick(_ p: CGPoint, kind: String) {
    let downType: CGEventType = kind == "right_click" ? .rightMouseDown : .leftMouseDown
    let upType: CGEventType = kind == "right_click" ? .rightMouseUp : .leftMouseUp
    let btn: CGMouseButton = kind == "right_click" ? .right : .left
    let clicks = kind == "triple_click" ? 3 : (kind == "double_click" ? 2 : 1)
    CGEvent(mouseEventSource: nil, mouseType: .mouseMoved, mouseCursorPosition: p, mouseButton: .left)?.post(tap: .cghidEventTap)
    Thread.sleep(forTimeInterval: 0.025)
    for n in 1...clicks {
        let d = CGEvent(mouseEventSource: nil, mouseType: downType, mouseCursorPosition: p, mouseButton: btn)
        let u = CGEvent(mouseEventSource: nil, mouseType: upType, mouseCursorPosition: p, mouseButton: btn)
        d?.setIntegerValueField(.mouseEventClickState, value: Int64(n))
        u?.setIntegerValueField(.mouseEventClickState, value: Int64(n))
        d?.post(tap: .cghidEventTap)
        Thread.sleep(forTimeInterval: 0.04)
        u?.post(tap: .cghidEventTap)
        Thread.sleep(forTimeInterval: 0.03)
    }
}

func postType(_ text: String) {
    let chars = Array(text.utf16)
    var i = 0
    while i < chars.count {
        let end = min(i + 16, chars.count)
        let chunk = Array(chars[i..<end])
        let down = CGEvent(keyboardEventSource: nil, virtualKey: 0, keyDown: true)
        let up = CGEvent(keyboardEventSource: nil, virtualKey: 0, keyDown: false)
        down?.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
        up?.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: chunk)
        down?.post(tap: .cghidEventTap)
        up?.post(tap: .cghidEventTap)
        Thread.sleep(forTimeInterval: 0.005)
        i = end
    }
}

func postHotkey(_ combo: String) -> Bool {
    let parts = combo.lowercased().split(separator: "+").map { String($0) }
    var flags = CGEventFlags()
    var keyStr = ""
    for p in parts {
        switch p {
        case "cmd", "command", "meta": flags.insert(.maskCommand)
        case "ctrl", "control": flags.insert(.maskControl)
        case "alt", "opt", "option": flags.insert(.maskAlternate)
        case "shift": flags.insert(.maskShift)
        default:
            if !keyStr.isEmpty { return false }
            keyStr = p
        }
    }
    guard let code = keyMap[keyStr] else { return false }
    let down = CGEvent(keyboardEventSource: nil, virtualKey: code, keyDown: true)
    let up = CGEvent(keyboardEventSource: nil, virtualKey: code, keyDown: false)
    down?.flags = flags
    up?.flags = flags
    down?.post(tap: .cghidEventTap)
    Thread.sleep(forTimeInterval: 0.02)
    up?.post(tap: .cghidEventTap)
    return true
}

func act(_ req: RequestIn) -> [String: String] {
    let kind = req.kind ?? ""
    let loc = req.locator ?? ""
    let background = req.background == true
    if kind == "open" {
        guard !background, let name = req.input, !name.isEmpty, launchOrFind(name) != nil else {
            return ["error": "cannot open application"]
        }
        return [:]
    }
    guard ["click", "double_click", "triple_click", "right_click", "hover", "type", "hotkey", "drag", "scroll"].contains(kind) else {
        return ["error": "unsupported macOS action"]
    }
    let app = AXUIElementCreateApplication(lastPID)
    guard windowCurrent(app) else { return ["error": "window changed, observe again"] }
    if let el = cachedElements[loc] {
        guard copyAttr(el, kAXRoleAttribute as CFString) != nil,
              (copyAttr(el, kAXEnabledAttribute as CFString) as? Bool) != false else {
            return ["error": "element unavailable"]
        }
        if kind == "click", axActions(el).contains("AXPress") {
            guard AXUIElementPerformAction(el, kAXPressAction as CFString) == .success else {
                return ["error": "accessibility press failed"]
            }
            return [:]
        }
        if kind == "type", AXUIElementSetAttributeValue(el, kAXValueAttribute as CFString, (req.input ?? "") as CFTypeRef) == .success {
            return [:]
        }
    }
    guard !background else { return ["error": "foreground input required"] }
    guard focusApp(app) else { return ["error": "window focus unavailable"] }
    if kind == "hotkey" {
        guard postHotkey(req.input ?? "") else { return ["error": "unsupported hotkey"] }
        if lastSparse { Thread.sleep(forTimeInterval: 0.25) }
        return [:]
    }
    if kind == "type" && loc.isEmpty {
        postType(req.input ?? "")
        return [:]
    }
    let center = CGPoint(x: lastWindowFrame.midX, y: lastWindowFrame.midY)
    let target = kind == "scroll" && loc.isEmpty ? center : pointFor(loc, req.x, req.y)
    guard let p = target, lastWindowFrame.contains(p) else { return ["error": "element unavailable"] }
    let savedCursor = CGEvent(source: nil)?.location
    defer { restoreCursor(savedCursor) }
    if kind == "scroll" || kind == "hover" {
        CGEvent(mouseEventSource: nil, mouseType: .mouseMoved, mouseCursorPosition: p, mouseButton: .left)?.post(tap: .cghidEventTap)
        Thread.sleep(forTimeInterval: 0.03)
        if kind == "hover" { return [:] }
        let raw = req.delta_y ?? 5
        let dir: Int32 = raw >= 0 ? -1 : 1
        let mag = abs(raw)
        let totalPx = mag <= 20 ? mag * 36 : min(mag, 900)
        let steps = max(1, min(14, totalPx / 30))
        let stepPx = dir * Int32(max(12, totalPx / steps))
        for _ in 0..<steps {
            if let ev = CGEvent(scrollWheelEvent2Source: nil, units: .pixel, wheelCount: 1, wheel1: stepPx, wheel2: 0, wheel3: 0) {
                ev.location = p
                ev.post(tap: .cghidEventTap)
            }
            Thread.sleep(forTimeInterval: 0.015)
        }
        Thread.sleep(forTimeInterval: lastSparse ? 0.25 : 0.10)
        return [:]
    }
    if kind == "drag" {
        let from = p
        guard let to = pointFor(req.to_locator, req.to_x, req.to_y), lastWindowFrame.contains(to) else {
            return ["error": "drag target unavailable"]
        }
        CGEvent(mouseEventSource: nil, mouseType: .mouseMoved, mouseCursorPosition: from, mouseButton: .left)?.post(tap: .cghidEventTap)
        Thread.sleep(forTimeInterval: 0.03)
        CGEvent(mouseEventSource: nil, mouseType: .leftMouseDown, mouseCursorPosition: from, mouseButton: .left)?.post(tap: .cghidEventTap)
        Thread.sleep(forTimeInterval: 0.04)
        let steps = 12
        for i in 1...steps {
            let t = CGFloat(i) / CGFloat(steps)
            let pt = CGPoint(x: from.x + (to.x - from.x) * t, y: from.y + (to.y - from.y) * t)
            CGEvent(mouseEventSource: nil, mouseType: .leftMouseDragged, mouseCursorPosition: pt, mouseButton: .left)?.post(tap: .cghidEventTap)
            Thread.sleep(forTimeInterval: 0.015)
        }
        Thread.sleep(forTimeInterval: 0.03)
        CGEvent(mouseEventSource: nil, mouseType: .leftMouseUp, mouseCursorPosition: to, mouseButton: .left)?.post(tap: .cghidEventTap)
        Thread.sleep(forTimeInterval: 0.02)
        Thread.sleep(forTimeInterval: lastSparse ? 0.25 : 0.12)
        return [:]
    }
    if kind == "type" {
        postClick(p, kind: "click")
        Thread.sleep(forTimeInterval: 0.03)
        guard copyAttr(app, kAXFrontmostAttribute as CFString) as? Bool == true, windowCurrent(app),
              postHotkey("cmd+a") else { return ["error": "text input lost focus"] }
        postType(req.input ?? "")
        return [:]
    }
    postClick(p, kind: kind)
    Thread.sleep(forTimeInterval: lastSparse ? 0.30 : 0.10)
    return [:]
}

let decoder = JSONDecoder()
let encoder = JSONEncoder()

func emit<T: Encodable>(_ value: T) {
    if let b = try? encoder.encode(value), let s = String(data: b, encoding: .utf8) {
        print(s)
    }
}

while let line = readLine() {
    guard let data = line.data(using: .utf8), let req = try? decoder.decode(RequestIn.self, from: data) else {
        print("{\"error\":\"invalid request\"}")
        fflush(stdout)
        continue
    }
    switch req.op {
    case "observe":
        emit(observe(req))
    case "screenshot":
        emit(screenshot(req))
    case "act":
        emit(act(req))
    default:
        print("{\"error\":\"unknown op\"}")
    }
    fflush(stdout)
}
