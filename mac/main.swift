import AppKit
import SwiftUI
import ServiceManagement

// Run inside the application bundle so the login item belongs to PortRelay,
// even when the active Go worker is installed in Application Support.
@available(macOS 13.0, *)
func loginItem(_ action:String) throws -> Bool {
    let service = SMAppService.mainApp
    switch action {
    case "enable":
        if service.status != .enabled { try service.register() }
    case "disable":
        if service.status != .notRegistered { try service.unregister() }
    default: break
    }
    return service.status == .enabled
}

if CommandLine.arguments.count == 3 && CommandLine.arguments[1] == "--login-item" {
    if #available(macOS 13.0, *) {
        do {
            let action = CommandLine.arguments[2]
            let enabled = try loginItem(action)
            if action == "enable" && !enabled {
                print("请在系统设置 → 通用 → 登录项中允许 PortRelay")
                exit(1)
            }
            print(enabled ? "enabled" : "disabled")
            exit(0)
        } catch { print(error.localizedDescription); exit(1) }
    }
    exit(1)
}


final class MenuApp: NSObject, NSApplicationDelegate, NSWindowDelegate {
    private let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
    private var core = Process()
    private var restartRequested = false
    private let dashboard = Dashboard()
    private var appearanceObserver: NSKeyValueObservation?
    private lazy var outline = template("MenuOutline")
    private lazy var filled = template("MenuFilled")
    private func template(_ name:String) -> NSImage? {
        guard let path = Bundle.main.url(forResource:name,withExtension:"png"),
              let image = NSImage(contentsOf:path) else {return nil}
        image.size = NSSize(width:18,height:18)
        image.isTemplate = true
        return image
    }
    private func syncDockAppearance() {
        let dark = NSApp.effectiveAppearance.bestMatch(from:[.darkAqua,.aqua]) == .darkAqua
        if let url = Bundle.main.url(forResource:dark ? "DockDark" : "PortRelay",withExtension:dark ? "png" : "icns"){
            NSApp.applicationIconImage = NSImage(contentsOf:url)
        }
    }
    private var window: NSWindow?
    private var dockMode: String {
        UserDefaults.standard.string(forKey:"dockMode") ?? "always"
    }
    private func applyDock(windowOpen:Bool) {
        let visible = dockMode == "always" || (dockMode == "window" && windowOpen)
        let policy: NSApplication.ActivationPolicy = visible ? .regular : .accessory
        if NSApp.activationPolicy() != policy { NSApp.setActivationPolicy(policy) }
    }
    @objc func chooseDock(_ sender:NSMenuItem) {
        guard let mode = sender.representedObject as? String else {return}
        UserDefaults.standard.set(mode,forKey:"dockMode")
        let open = window?.isVisible == true || window?.isMiniaturized == true
        applyDock(windowOpen:open)
        for choice in sender.menu?.items ?? [] { choice.state = choice === sender ? .on : .off }
        if open && window?.isMiniaturized != true { showWindow() }
    }
    private var windowClosed = true
    private func presentationChanged(_ visible: Bool) {
        guard dashboard.visible != visible else { return }
        dashboard.setVisible(visible)
        if core.isRunning {
            schedulePoll()
            if visible { poll() }
        }
    }
    func windowDidChangeOcclusionState(_ notification: Notification) {
        presentationChanged(!windowClosed && window?.occlusionState.contains(.visible) == true && window?.isMiniaturized == false)
    }
    func windowDidMiniaturize(_ notification: Notification) { presentationChanged(false) }
    func windowDidDeminiaturize(_ notification: Notification) { presentationChanged(!windowClosed) }
    func windowWillClose(_ notification: Notification) {
        windowClosed = true
        presentationChanged(false)
        DispatchQueue.main.async { [weak self] in
            guard let self, !self.quitting else {return}
            self.applyDock(windowOpen:self.window?.isVisible == true)
        }
    }
    @objc func showWindow() {
        applyDock(windowOpen:true)
        if window == nil {
            let root = AppView(model: dashboard, openLog: { [weak self] in self?.openLog() },
                               openFolder: { [weak self] in self?.openFolder() }, disconnect: { [weak self] in self?.disconnectAll() }, restart: { [weak self] in self?.restartCore() })
            let w = NSWindow(contentViewController: NSHostingController(rootView:root))
            w.title = "PortRelay"
            w.styleMask = [.titled,.closable,.miniaturizable,.resizable,.fullSizeContentView]
            w.titleVisibility = .hidden
            w.titlebarAppearsTransparent = true
            w.titlebarSeparatorStyle = .none
            w.isReleasedWhenClosed = false
            w.delegate = self
            w.setContentSize(NSSize(width:1060,height:740))
            w.center()
            w.setFrameAutosaveName("PortRelayDashboard")
            window = w
        }
        windowClosed = false
        NSApp.activate(ignoringOtherApps:true)
        if window?.isMiniaturized == true { window?.deminiaturize(nil) }
        window?.makeKeyAndOrderFront(nil)
        presentationChanged(true)
    }
    func applicationShouldHandleReopen(_ sender:NSApplication, hasVisibleWindows flag:Bool) -> Bool {
        showWindow()
        return true
    }
    func applicationShouldTerminateAfterLastWindowClosed(_ sender:NSApplication) -> Bool { false }
    private func setupMenu() {
        let main = NSMenu()
        let appMenu = NSMenu()
        main.addItem(withTitle:"",action:nil,keyEquivalent:"").submenu = appMenu
        appMenu.addItem(withTitle:"关闭窗口",action:#selector(NSWindow.performClose(_:)),keyEquivalent:"w")
        appMenu.addItem(withTitle:"退出 PortRelay",action:#selector(NSApplication.terminate(_:)),keyEquivalent:"q")
        let edit = NSMenu(title:"编辑")
        main.addItem(withTitle:"",action:nil,keyEquivalent:"").submenu = edit
        for (title,key,action) in [("撤销","z","undo:"),("剪切","x","cut:"),("拷贝","c","copy:"),("粘贴","v","paste:"),("全选","a","selectAll:")] {
            edit.addItem(withTitle:title,action:NSSelectorFromString(action),keyEquivalent:key)
        }
        NSApp.mainMenu = main
    }
    private var web: URL?
    private var timer: Timer?
    private var quitting = false
    private let folder: URL = {
        let appFolder = Bundle.main.bundleURL.deletingLastPathComponent()
        if appFolder.lastPathComponent == "Applications" {
            return FileManager.default.urls(for:.applicationSupportDirectory, in:.userDomainMask)[0].appendingPathComponent("PortRelay")
        }
        return appFolder
    }()
    @objc func disconnectAll() {
        guard let web, core.isRunning else { return }
        let alert = NSAlert()
        alert.messageText = "断开全部 PortRelay 连接？"
        alert.informativeText = "现有传输将中断，本机监听保持开启。新连接将重新选路。"
        alert.addButton(withTitle:"取消")
        alert.addButton(withTitle:"断开全部")
        NSApp.activate(ignoringOtherApps:true)
        guard alert.runModal() == .alertSecondButtonReturn else {return}
        var request = URLRequest(url:web.appendingPathComponent("api/disconnect"))
        request.httpMethod = "POST"
        request.setValue("application/json",forHTTPHeaderField:"Content-Type")
        request.setValue(web.absoluteString,forHTTPHeaderField:"Origin")
        request.setValue("save",forHTTPHeaderField:"X-PortRelay")
        URLSession.shared.dataTask(with:request) { _,response,error in
            DispatchQueue.main.async {
                if (response as? HTTPURLResponse)?.statusCode != 204 {
                    let failure = NSAlert()
                    failure.messageText = error?.localizedDescription ?? "断开失败，请查看核心日志"
                    failure.runModal()
                }
                self.poll()
            }
        }.resume()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        item.button?.setAccessibilityLabel("PortRelay")
        appearanceObserver = NSApp.observe(\.effectiveAppearance,options:[.initial,.new]) { [weak self] _,_ in
            DispatchQueue.main.async { self?.syncDockAppearance() }
        }
        if #available(macOS 13.0, *) {
            let old = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent("Library/LaunchAgents/local.portrelay.login.plist")
            if let item = NSDictionary(contentsOf:old),
               item["Label"] as? String == "local.portrelay.login",
               item["ProgramArguments"] as? [String] == ["/usr/bin/open","-gj",Bundle.main.bundlePath,"--args","--login"] {
                do {
                    if try loginItem("enable") { try FileManager.default.removeItem(at:old) }
                } catch { NSLog("登录项迁移失败 %@",error.localizedDescription) }
            }
        }
        setupMenu()
        update(["启动中…"])
        if !CommandLine.arguments.contains("--login") { showWindow() }
        else { applyDock(windowOpen:false) }
        startCore()
    }
    @objc func restartCore() {
        guard !restartRequested else {return}
        if !core.isRunning {startCore();return}
        let alert = NSAlert()
        alert.messageText = "重启 PortRelay 核心？"
        alert.informativeText = "所有连接会断开。核心将重新读取配置和证书，保留转发开关状态。"
        alert.addButton(withTitle:"取消")
        alert.addButton(withTitle:"重启核心")
        NSApp.activate(ignoringOtherApps:true)
        guard alert.runModal() == .alertSecondButtonReturn else {return}
        guard core.isRunning else {startCore();return}
        restartRequested = true
        update(["核心重启中…"])
        core.terminate()
    }
    private func startCore() {
        guard !quitting, !core.isRunning else {return}
        timer?.invalidate()
        restartRequested = false
        core = Process()
        var environment = ProcessInfo.processInfo.environment
        environment["PORTRELAY_MANAGED"] = "1"
        if #available(macOS 13.0, *), let executable = Bundle.main.executableURL {
            environment["PORTRELAY_LOGIN_APP"] = executable.path
        }
        core.environment = environment
        update(["正在启动核心…"])
        do {
            let file = folder.appendingPathComponent("client.json")
            if !FileManager.default.fileExists(atPath:file.path), let starter=Bundle.main.url(forResource:"starter",withExtension:"json") {
                try FileManager.default.createDirectory(at:folder,withIntermediateDirectories:true,attributes:[.posixPermissions:0o700])
                try FileManager.default.copyItem(at:starter,to:file)
            }
            let json = try JSONSerialization.jsonObject(with: Data(contentsOf: file)) as? [String: Any]
            guard let addr = json?["web"] as? String, let url = URL(string:"http://" + addr),
                  url.host == "127.0.0.1", url.port != nil else { update(["请配置 client.json 的 web 地址"]); return }
            web = url
            dashboard.url = url
            core.executableURL = Bundle.main.url(forResource:"portrelay-mac",withExtension:nil)
            core.arguments = [file.path]
            core.currentDirectoryURL = folder
            let log = folder.appendingPathComponent("client.log")
            if !FileManager.default.fileExists(atPath:log.path) {
                FileManager.default.createFile(atPath:log.path,contents:nil,attributes:[.posixPermissions:0o600])
            }
            let out = try FileHandle(forWritingTo:log)
            out.seekToEndOfFile()
            core.standardError = out
            core.terminationHandler = { ended in DispatchQueue.main.async {
                guard !self.quitting, ended === self.core else {return}
                self.timer?.invalidate()
                if self.restartRequested || ended.terminationStatus == 75 {
                    self.startCore()
                } else {
                    self.update(["核心已退出，请查看日志"])
                }
            }}
            try core.run()
            schedulePoll()
            poll()
        } catch {update([error.localizedDescription])}
    }
    private func schedulePoll() {
        timer?.invalidate()
        timer = Timer.scheduledTimer(withTimeInterval:dashboard.visible ? 2 : 5, repeats:true) { [weak self] _ in self?.poll() }
        timer?.tolerance = dashboard.visible ? 0.2 : 0.5
    }
    private var forwarding = true
    private var autoStart = false
    @objc func changePower() {
        if forwarding {
            let alert = NSAlert()
            alert.messageText = "关闭本机端口转发？"
            alert.informativeText = "断开所有连接并停止监听，管理页仍可使用。"
            alert.addButton(withTitle:"取消")
            alert.addButton(withTitle:"关闭转发")
            NSApp.activate(ignoringOtherApps:true)
            guard alert.runModal() == .alertSecondButtonReturn else { return }
        }
        changeRuntime("forwarding",!forwarding)
    }
    @objc func changeLogin(){ changeRuntime("autoStart",!autoStart) }
    private func changeRuntime(_ key:String,_ enabled:Bool) {
        guard let web, core.isRunning else {return}
        var request = URLRequest(url:web.appendingPathComponent("api/runtime"))
        request.httpMethod = "POST"
        request.httpBody = try? JSONEncoder().encode([key:enabled])
        request.setValue("application/json",forHTTPHeaderField:"Content-Type")
        request.setValue(web.absoluteString,forHTTPHeaderField:"Origin")
        request.setValue("save",forHTTPHeaderField:"X-PortRelay")
        URLSession.shared.dataTask(with:request) { data,response,error in
            DispatchQueue.main.async {
                if (response as? HTTPURLResponse)?.statusCode != 204 {
                    let alert = NSAlert()
                    alert.messageText = error?.localizedDescription ?? data.flatMap { String(data:$0,encoding:.utf8) } ?? "设置失败"
                    alert.runModal()
                }
                self.poll()
            }
        }.resume()
    }
    private var lastMenu: [String] = []
    private var menuReady = false
    private func update(_ lines:[String], ready:Bool = false) {
        if lastMenu == lines && menuReady == ready { return }
        lastMenu = lines
        menuReady = ready
        item.button?.image = ready && forwarding ? filled : outline
        if !ready { dashboard.message = lines.joined(separator:" · "); dashboard.snapshot = nil }
        let menu = NSMenu()
        for line in ["PortRelay"] + lines {
            menu.addItem(withTitle:line,action:nil,keyEquivalent:"")
        }
        menu.addItem(.separator())
        func button(_ title:String,_ action:Selector,_ key:String) {
            let entry = menu.addItem(withTitle:title,action:action,keyEquivalent:key)
            entry.target = self
        }
        button("打开 PortRelay 窗口",#selector(showWindow),",")
        if ready {
            button("打开 Web 管理页",#selector(openPage),"")
            button(forwarding ? "关闭转发" : "开启转发",#selector(changePower),"")
            if forwarding {button("断开全部连接",#selector(disconnectAll),"")}
            button("登录时启动",#selector(changeLogin),"")
            menu.items.last?.state = autoStart ? .on : .off
        }
        button("重启核心",#selector(restartCore),"")
        let dock = NSMenu(title:"Dock 图标")
        for (mode,label) in [("always","始终显示"),("window","仅窗口打开时显示"),("never","始终隐藏")] {
            let choice = dock.addItem(withTitle:label,action:#selector(chooseDock(_:)),keyEquivalent:"")
            choice.target = self
            choice.representedObject = mode
            choice.state = mode == dockMode ? .on : .off
        }
        menu.addItem(withTitle:"Dock 图标",action:nil,keyEquivalent:"").submenu = dock
        button("查看日志",#selector(openLog),"")
        button("打开配置目录",#selector(openFolder),"")
        button("退出 PortRelay",#selector(quit),"q")
        item.menu = menu
        item.button?.toolTip = lines.joined(separator:"\n")
    }
    private func poll() {
        guard let web, core.isRunning else {return}
        let current = core
        let request = URLRequest(url:web.appendingPathComponent("api/menu"),cachePolicy:.reloadIgnoringLocalCacheData,timeoutInterval:1.5)
        URLSession.shared.dataTask(with:request) { data,_,_ in
            DispatchQueue.main.async {
                guard current === self.core, self.core.isRunning, !self.restartRequested else {return}
                guard let data, let snapshot = try? JSONDecoder().decode(Snapshot.self, from:data),
                      let state = try? JSONSerialization.jsonObject(with:data) as? [String:Any],
                      let rows = state["rows"] as? [String:[String:Any]] else {
                    if self.dashboard.snapshot == nil { self.update(["连接管理页中…"]) }
                    return
                }
                if self.dashboard.snapshot?.pid != snapshot.pid { self.dashboard.snapshot = snapshot }
                var lines = rows.keys.sorted().map { addr in
                    let last = rows[addr]?["last"] as? String ?? ""
                    let summary = rows[addr]?["summary"] as? String ?? ""
                    let active = rows[addr]?["active"] as? [String:Int] ?? [:]
                    let route = active.isEmpty ? (last.isEmpty ? "" : " · 最近 " + last) : " · " + active.keys.sorted().joined(separator:" / ")
                    return addr + "   " + summary + route
                }
                let running = state["forwarding"] as? Bool ?? true
                var login = state["autoStart"] as? Bool ?? false
                if #available(macOS 13.0, *) {
                    let actual = SMAppService.mainApp.status == .enabled
                    if actual != login, let web = self.web {
                        let refresh = web.appendingPathComponent("api/menu").appending(queryItems:[URLQueryItem(name:"login",value:"refresh")])
                        URLSession.shared.dataTask(with:refresh).resume()
                    }
                    login = actual
                }
                if running != self.forwarding || login != self.autoStart {self.menuReady = false}
                self.forwarding = running
                self.autoStart = login
                if !running { lines = ["转发已关闭"] }
                if let warning = state["warning"] as? String, !warning.isEmpty {lines.append(warning)}
                self.update(lines,ready:true)
            }
        }.resume()
    }
    @objc func openPage(){if let web {NSWorkspace.shared.open(web)}}
    @objc func openLog(){NSWorkspace.shared.open(folder.appendingPathComponent("client.log"))}
    @objc func openFolder(){NSWorkspace.shared.open(folder)}
    @objc func quit(){NSApp.terminate(nil)}
    func applicationWillTerminate(_ notification: Notification){
        quitting = true
        if core.isRunning {core.terminate()}
    }
}
let app = NSApplication.shared
let delegate = MenuApp()
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()
