// AppKit shell of "Instalar Megamind". All decisions live in Core.swift; this
// file only shows screens, runs the verified assistant and reacts to buttons.
import AppKit

final class Controller: NSObject, NSWindowDelegate {
    let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 560, height: 420), styleMask: [.titled, .closable, .miniaturizable], backing: .buffered, defer: false)
    let titleLabel = NSTextField(labelWithString: "")
    let bodyLabel = NSTextField(wrappingLabelWithString: "")
    let stepLabel = NSTextField(labelWithString: "")
    let progress = NSProgressIndicator()
    let modePicker = NSPopUpButton()
    let buttons = NSStackView()
    let detailsToggle = NSButton(title: "Mostrar detalhes", target: nil, action: nil)
    let detailsScroll = NSTextView.scrollableTextView()

    let paths = Paths(home: FileManager.default.homeDirectoryForCurrentUser)
    let resources = Bundle.main.resourceURL!
    var ux: UX!
    var log: Log!
    var manifest: EmbeddedManifest?
    var mode = "completo"
    var granted: [String] = []
    var child: Child?
    var cancelled = false
    var loginLink: URL?
    var screen: Screen?
    var rechecks = 0
    var lockFD: Int32 = -1

    func start() {
        buildWindow()
        guard let data = try? Data(contentsOf: resources.appendingPathComponent("ux.json")), let table = try? UX(data: data) else {
            fatal("O instalador está incompleto. Baixe-o novamente pelo site do Megamind.")
            return
        }
        ux = table
        log = Log(dir: paths.logs, home: paths.home.path)
        log.write("Instalador Megamind \(buildVersion) canal=\(buildChannel)")
        modePicker.removeAllItems()
        for m in modes { modePicker.addItem(withTitle: ux.modes[m] ?? m) }
        #if !arch(arm64)
        return show(ux.screen("app:unsupported"))
        #endif
        if geteuid() == 0 { return show(ux.screen("app:elevated")) }
        if !takeLock() { return show(ux.screen("app:busy")) }
        do {
            manifest = try loadPackage(resources: resources, manifestSHA256: buildManifestSHA256, channel: buildChannel)
        } catch {
            log.write("pacote: verificação falhou")
            return show(ux.screen("app:package_invalid"))
        }
        if let saved = try? String(contentsOf: paths.support.appendingPathComponent("modo"), encoding: .utf8), modes.contains(saved) {
            mode = saved
        }
        modePicker.selectItem(at: modes.firstIndex(of: mode) ?? 0)
        runAssistant(check: true)
    }

    // MARK: window

    func buildWindow() {
        window.title = buildChannel == "dev" ? "Instalar Megamind (dev)" : "Instalar Megamind"
        window.delegate = self
        titleLabel.font = .boldSystemFont(ofSize: 18)
        bodyLabel.preferredMaxLayoutWidth = 500
        stepLabel.textColor = .secondaryLabelColor
        stepLabel.lineBreakMode = .byTruncatingMiddle
        progress.style = .bar
        progress.isIndeterminate = true
        buttons.orientation = .horizontal
        buttons.spacing = 8
        detailsToggle.target = self
        detailsToggle.action = #selector(toggleDetails)
        detailsToggle.bezelStyle = .inline
        detailsScroll.isHidden = true
        detailsScroll.heightAnchor.constraint(equalToConstant: 140).isActive = true
        (detailsScroll.documentView as? NSTextView)?.isEditable = false
        (detailsScroll.documentView as? NSTextView)?.font = .monospacedSystemFont(ofSize: 11, weight: .regular)
        var views: [NSView] = []
        if buildChannel == "dev" {
            let dev = NSTextField(labelWithString: "Canal de desenvolvimento – não distribuir")
            dev.textColor = .systemRed
            views.append(dev)
        }
        views += [titleLabel, bodyLabel, modePicker, progress, stepLabel, buttons, detailsToggle, detailsScroll]
        let stack = NSStackView(views: views)
        stack.orientation = .vertical
        stack.alignment = .leading
        stack.spacing = 12
        stack.edgeInsets = NSEdgeInsets(top: 24, left: 24, bottom: 24, right: 24)
        stack.translatesAutoresizingMaskIntoConstraints = false
        window.contentView = NSView()
        window.contentView!.addSubview(stack)
        NSLayoutConstraint.activate([
            stack.leadingAnchor.constraint(equalTo: window.contentView!.leadingAnchor),
            stack.trailingAnchor.constraint(equalTo: window.contentView!.trailingAnchor),
            stack.topAnchor.constraint(equalTo: window.contentView!.topAnchor),
            detailsScroll.widthAnchor.constraint(equalTo: stack.widthAnchor, constant: -48),
        ])
        window.center()
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    func show(_ s: Screen, busy: Bool = false) {
        screen = s
        titleLabel.stringValue = s.title
        bodyLabel.stringValue = s.body
        modePicker.isHidden = !s.actions.contains("install")
        progress.isHidden = !busy
        if busy { progress.startAnimation(nil) } else { progress.stopAnimation(nil); stepLabel.stringValue = "" }
        if !s.message.isEmpty { appendDetail("Mensagem do assistente: " + s.message) }
        buttons.arrangedSubviews.forEach { $0.removeFromSuperview() }
        for action in s.actions where action != "open_git" {
            let b = NSButton(title: ux?.labels[action] ?? action, target: self, action: #selector(act(_:)))
            b.identifier = NSUserInterfaceItemIdentifier(action)
            if action == "reopen_browser" { b.isEnabled = loginLink != nil }
            if action == s.actions.first { b.keyEquivalent = "\r" }
            buttons.addArrangedSubview(b)
        }
    }

    func fatal(_ text: String) {
        show(Screen(key: "fatal", title: "Instalador danificado", body: text, actions: ["close"], autoRecheck: false, consent: [], message: ""))
        let b = buttons.arrangedSubviews.first as? NSButton
        b?.title = "Fechar"
    }

    func appendDetail(_ line: String) {
        guard let tv = detailsScroll.documentView as? NSTextView else { return }
        tv.textStorage?.append(NSAttributedString(string: line + "\n", attributes: [.font: NSFont.monospacedSystemFont(ofSize: 11, weight: .regular), .foregroundColor: NSColor.labelColor]))
        tv.scrollToEndOfDocument(nil)
    }

    @objc func toggleDetails() {
        detailsScroll.isHidden.toggle()
        detailsToggle.title = detailsScroll.isHidden ? "Mostrar detalhes" : "Ocultar detalhes"
    }

    // MARK: actions

    @objc func act(_ sender: NSButton) {
        guard let action = sender.identifier?.rawValue else { return }
        let site = URL(string: manifest?.site ?? buildSite)!
        if action == "open_download" { NSWorkspace.shared.open(site.appendingPathComponent("baixar")); return }
        guard let manifest = manifest, action != "close" else { NSApp.terminate(nil); return }
        switch action {
        case "install":
            mode = modes[max(0, modePicker.indexOfSelectedItem)]
            granted = []
            try? FileManager.default.createDirectory(at: paths.support, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            try? mode.write(to: paths.support.appendingPathComponent("modo"), atomically: true, encoding: .utf8)
            runAssistant(check: false)
        case "retry":
            runAssistant(check: false)
        case "recheck":
            rechecks = 0
            runAssistant(check: true)
        case "consent":
            // Explicit click only; tokens come from the verified assistant's
            // own request and were filtered against the shared whitelist.
            granted = Array(Set(granted + (screen?.consent ?? []))).sorted()
            log.write("consentimento concedido: " + granted.joined(separator: ","))
            runAssistant(check: false)
        case "login":
            runLogin(site: manifest.site)
        case "reopen_browser":
            if let u = loginLink { NSWorkspace.shared.open(u) }
        case "open_app":
            openDesktop()
        case "open_invites":
            if let url = URL(string: "/app#convites", relativeTo: site) { NSWorkspace.shared.open(url.absoluteURL) }
        case "save_report":
            saveReport()
        case "cancel":
            confirmCancel()
        default:
            NSApp.terminate(nil)
        }
    }

    func runAssistant(check: Bool) {
        guard let manifest = manifest else { return }
        let data: Data
        do { data = try assistant(manifest, mode: mode, resources: resources) } catch {
            log.write("pacote: assistente \(mode) não confere")
            return show(ux.screen("app:package_invalid"))
        }
        let work: URL
        do {
            work = try makeWorkDir()
            try data.write(to: work.appendingPathComponent("assistente.sh"))
            try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: work.appendingPathComponent("assistente.sh").path)
        } catch {
            return show(ux.screen("app:no_result"))
        }
        let result = work.appendingPathComponent("resultado.json")
        let env = assistantEnvironment(base: baseEnvironment(home: paths.home, tmp: work, inherited: ProcessInfo.processInfo.environment),
                                       result: result, check: check, consent: check ? [] : granted)
        log.write("assistente: modo=\(mode) verificar=\(check) consentimento=\(check ? "" : granted.joined(separator: ","))")
        show(ux.screen(check ? "app:checking" : "app:running"), busy: true)
        cancelled = false
        var last: String?
        let c = Child(executable: URL(fileURLWithPath: "/bin/bash"), arguments: [work.appendingPathComponent("assistente.sh").path], environment: env, directory: work)
        child = c
        do {
            try c.start(onLine: { [weak self] raw in
                guard let self = self else { return }
                if raw.hasPrefix("MEGAMIND_SETUP_RESULT ") { last = raw }
                let line = self.log.write(raw)
                DispatchQueue.main.async {
                    self.appendDetail(line)
                    if !raw.hasPrefix("MEGAMIND_SETUP_RESULT "), !line.trimmingCharacters(in: .whitespaces).isEmpty { self.stepLabel.stringValue = line }
                }
            }, onExit: { [weak self] code in
                let r = readResult(file: result, lastResultLine: last)
                try? FileManager.default.removeItem(at: work)
                DispatchQueue.main.async { self?.finished(result: r, exit: code, check: check) }
            })
        } catch {
            try? FileManager.default.removeItem(at: work)
            show(ux.screen("app:no_result"))
        }
    }

    func finished(result: [String: Any]?, exit: Int32, check: Bool) {
        child = nil
        if cancelled { return show(ux.screen("app:cancelled")) }
        let s = present(result: result, exit: exit, mode: mode, ux: ux)
        log.write("resultado: tela=\(s.key) saída=\(exit) outcome=\(result?["outcome"] as? String ?? "-") code=\(result?["code"] as? String ?? "-")")
        show(s)
        if s.autoRecheck && rechecks < 8 {
            rechecks += 1
            DispatchQueue.main.asyncAfter(deadline: .now() + 15) { [weak self] in
                if self?.screen?.key == s.key && self?.child == nil { self?.runAssistant(check: true) }
            }
        } else if !s.autoRecheck {
            rechecks = 0
        }
    }

    /// Sign-in is its own step: mm opens the browser; its output (with the
    /// sign-in link) is never logged or shown, only kept to reopen the page.
    func runLogin(site: String) {
        guard FileManager.default.isExecutableFile(atPath: paths.mm.path) else { return runAssistant(check: true) }
        let work: URL
        do { work = try makeWorkDir() } catch { return show(ux.screen("app:no_result")) }
        loginLink = nil
        cancelled = false
        log.write("entrada: iniciada")
        show(ux.screen("app:login_running"), busy: true)
        let c = Child(executable: paths.mm, arguments: ["login", "--site", site],
                      environment: baseEnvironment(home: paths.home, tmp: work, inherited: ProcessInfo.processInfo.environment), directory: work)
        child = c
        do {
            try c.start(onLine: { [weak self] raw in
                guard let u = loginURL(from: raw, site: site) else { return }
                DispatchQueue.main.async {
                    self?.loginLink = u
                    (self?.buttons.arrangedSubviews.first { ($0 as? NSButton)?.identifier?.rawValue == "reopen_browser" } as? NSButton)?.isEnabled = true
                }
            }, onExit: { [weak self] code in
                try? FileManager.default.removeItem(at: work)
                DispatchQueue.main.async {
                    guard let self = self else { return }
                    self.child = nil
                    self.loginLink = nil
                    self.log.write("entrada: terminou com código \(code)")
                    if self.cancelled || code != 0 { return self.show(self.ux.screen("app:login_cancelled")) }
                    self.runAssistant(check: true)
                }
            })
        } catch {
            show(ux.screen("app:login_cancelled"))
        }
    }

    /// Opens the current app by bundle identifier only, never the legacy
    /// app.megamind.desktop or a bundle that merely has the same name.
    func openDesktop() {
        guard let url = NSWorkspace.shared.urlForApplication(withBundleIdentifier: desktopBundleID) else {
            return show(ux.screen("install_required"))
        }
        NSWorkspace.shared.openApplication(at: url, configuration: NSWorkspace.OpenConfiguration()) { _, error in
            if error == nil { DispatchQueue.main.async { NSApp.terminate(nil) } }
        }
    }

    func saveReport() {
        let panel = NSSavePanel()
        panel.nameFieldStringValue = "Relatorio-Instalador-Megamind.txt"
        panel.beginSheetModal(for: window) { [weak self] r in
            guard r == .OK, let url = panel.url, let self = self else { return }
            let text = "Instalador Megamind \(buildVersion) (\(buildChannel))\nmacOS \(ProcessInfo.processInfo.operatingSystemVersionString)\n\n" + self.log.text + "\n"
            try? text.write(to: url, atomically: true, encoding: .utf8)
        }
    }

    func confirmCancel() {
        let a = NSAlert()
        a.messageText = "Interromper?"
        a.informativeText = "O que já foi instalado é mantido. Você pode continuar depois abrindo o instalador de novo."
        a.addButton(withTitle: "Continuar instalando")
        a.addButton(withTitle: "Interromper")
        a.beginSheetModal(for: window) { [weak self] r in
            if r == .alertSecondButtonReturn { self?.cancelled = true; self?.child?.terminate() }
        }
    }

    func windowShouldClose(_ sender: NSWindow) -> Bool {
        if child == nil { return true }
        confirmCancel()
        return false
    }

    func windowWillClose(_ notification: Notification) { NSApp.terminate(nil) }

    func takeLock() -> Bool {
        try? FileManager.default.createDirectory(at: paths.support, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        lockFD = open(paths.support.appendingPathComponent("instalador.lock").path, O_CREAT | O_RDWR, 0o600)
        return lockFD >= 0 && flock(lockFD, LOCK_EX | LOCK_NB) == 0
    }
}

// Headless self-check used by verify-release: validates the embedded package
// without creating any window or running an assistant.
if CommandLine.arguments.dropFirst().first == "--verificar-pacote" {
    let ok = (try? loadPackage(resources: Bundle.main.resourceURL!, manifestSHA256: buildManifestSHA256, channel: buildChannel)) != nil
    print(ok ? "pacote ok \(buildChannel) \(buildVersion)" : "pacote inválido")
    exit(ok ? 0 : 1)
}
let app = NSApplication.shared
app.setActivationPolicy(.regular)
let controller = Controller()
controller.start()
app.run()
