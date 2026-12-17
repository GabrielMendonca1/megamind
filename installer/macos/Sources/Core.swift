// Core of the macOS installer: no AppKit here, so it is unit-tested by
// tests/run.sh with a plain swiftc build. Mirrors windows/Core.cs; both read
// shared/ux.json and are checked against shared/cases.json.
import CryptoKit
import Foundation

let setupSchema = "megamind.setup/1"
let expectedPlatform = "macos-aarch64"
let desktopBundleID = "br.com.ogtecnologia.megamind"
let modes = ["completo", "terminal", "agente"]
// Exit code the assistant must use for each outcome (contract megamind.setup/1).
let exitForOutcome: [String: Int32] = ["ready": 0, "personal": 0, "installed": 0, "pending": 4, "action_required": 3, "error": 1, "unsupported": 2]

func sha256Hex(_ data: Data) -> String {
    SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
}

// MARK: - Shared UX table

struct UXScreen {
    var title: String
    var body: String
    var actions: [String]
    var outcome: String
    var autoRecheck: Bool
}

struct UX {
    var screens: [String: UXScreen] = [:]
    var consent: [String: String] = [:]
    var labels: [String: String] = [:]
    var modes: [String: String] = [:]

    init(data: Data) throws {
        guard let root = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              root["schema"] as? String == "megamind.installer.ux/1",
              let screens = root["screens"] as? [String: [String: Any]] else {
            throw InstallerError.invalid("ux.json")
        }
        for (key, s) in screens {
            self.screens[key] = UXScreen(title: s["title"] as? String ?? "", body: s["body"] as? String ?? "",
                                         actions: s["actions"] as? [String] ?? [], outcome: s["outcome"] as? String ?? "",
                                         autoRecheck: s["auto_recheck"] as? Bool ?? false)
        }
        consent = root["consent"] as? [String: String] ?? [:]
        labels = root["labels"] as? [String: String] ?? [:]
        modes = root["modes"] as? [String: String] ?? [:]
    }

    func screen(_ key: String) -> Screen {
        let s = screens[key] ?? UXScreen(title: key, body: "", actions: ["close"], outcome: "", autoRecheck: false)
        return Screen(key: key, title: s.title, body: s.body, actions: s.actions, autoRecheck: s.autoRecheck, consent: [], message: "")
    }
}

struct Screen: Equatable {
    var key: String
    var title: String
    var body: String
    var actions: [String]
    var autoRecheck: Bool
    var consent: [String]
    var message: String
}

enum InstallerError: Error, Equatable {
    case invalid(String)
}

// MARK: - Result → screen

/// Decides what the person sees. Success is only shown when the result file
/// is well formed, belongs to this mode and platform, and its outcome agrees
/// with the exit code. Anything else is "not confirmed", never success.
func present(result: [String: Any]?, exit: Int32, mode: String, platform: String = expectedPlatform, ux: UX) -> Screen {
    guard let r = result, r["schema"] as? String == setupSchema, r["mode"] as? String == mode,
          r["platform"] as? String == platform, let outcome = r["outcome"] as? String,
          let want = exitForOutcome[outcome], want == exit,
          outcome != "installed" || mode == "agente" else {
        return ux.screen("app:no_result")
    }
    let code = r["code"] as? String ?? ""
    var key = (ux.screens[code]?.outcome == outcome) ? code : "outcome:" + outcome
    var tokens: [String] = []
    if ux.screens[key]?.actions.contains("consent") == true {
        tokens = r["consent"] as? [String] ?? []
        if tokens.isEmpty || tokens.contains(where: { ux.consent[$0] == nil }) || Set(tokens).count != tokens.count {
            key = "outcome:" + outcome
            tokens = []
        }
    }
    var s = ux.screen(key)
    if outcome == "error" && r["retryable"] as? Bool != true {
        s.actions.removeAll { $0 == "retry" }
    }
    if mode != "completo" {
        s.actions.removeAll { $0 == "open_app" }
    }
    if !tokens.isEmpty {
        let desktop = (r["components"] as? [String: Any])?["desktop"] as? [String: Any] ?? [:]
        let legacy = r["legacy"] as? [String: Any] ?? [:]
        let values = ["{legacy_identity}": legacy["identity"] as? String ?? "anterior",
                      "{legacy_version}": legacy["version"] as? String ?? "",
                      "{desktop_version}": desktop["version"] as? String ?? "atual",
                      "{desktop_expected}": desktop["expected"] as? String ?? "a nova versão"]
        let text = tokens.map { t -> String in
            var line = ux.consent[t]!
            for (k, v) in values { line = line.replacingOccurrences(of: k, with: v) }
            return line.replacingOccurrences(of: " )", with: ")")
        }.joined(separator: "\n\n")
        s.body = s.body.replacingOccurrences(of: "{consent_text}", with: text)
        s.consent = tokens
    }
    s.message = redact(r["message"] as? String ?? "", home: "")
    return s
}

/// Reads the result file written by the assistant, falling back to the last
/// MEGAMIND_SETUP_RESULT stdout line. Invalid JSON yields nil.
func readResult(file: URL, lastResultLine: String?) -> [String: Any]? {
    var data = try? Data(contentsOf: file)
    if data == nil, let line = lastResultLine, line.hasPrefix("MEGAMIND_SETUP_RESULT ") {
        data = line.dropFirst("MEGAMIND_SETUP_RESULT ".count).data(using: .utf8)
    }
    guard let d = data, d.count < 1 << 20 else { return nil }
    return (try? JSONSerialization.jsonObject(with: d)) as? [String: Any]
}

// MARK: - Redaction

private func regex(_ p: String) -> NSRegularExpression {
    try! NSRegularExpression(pattern: p, options: [])
}

private let urlPattern = regex(#"(https?://[^/\s'"<>?#]+)[/?#][^\s'"<>]*"#)
private let emailPattern = regex(#"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}"#)
private let secretPattern = try! NSRegularExpression(pattern: #"\b(code|token|otp|secret|password|senha|verifier|challenge|codigo|código)(\s*[=:]\s*)[^\s,;&]+"#, options: [.caseInsensitive])
private let opaquePattern = regex(#"[A-Za-z0-9_-]{24,}"#)
private let hexOnly = regex(#"^[0-9a-fA-F]+$"#)

/// Removes what must never reach a log, a report or the details view: URL
/// paths and queries (login links, invitations), e-mails, codes, tokens and
/// the home directory. Same rules as windows/Core.cs.
func redact(_ line: String, home: String) -> String {
    if line.hasPrefix("MEGAMIND_SETUP_RESULT ") { return "MEGAMIND_SETUP_RESULT [omitido]" }
    var s = line
    if !home.isEmpty { s = s.replacingOccurrences(of: home, with: "~") }
    s = replace(urlPattern, in: s, with: "$1/…")
    s = replace(emailPattern, in: s, with: "[e-mail]")
    s = replace(secretPattern, in: s, with: "$1$2[removido]")
    let ns = s as NSString
    var out = ""
    var last = 0
    for m in opaquePattern.matches(in: s, range: NSRange(location: 0, length: ns.length)) {
        let token = ns.substring(with: m.range)
        out += ns.substring(with: NSRange(location: last, length: m.range.location - last))
        out += hexOnly.firstMatch(in: token, range: NSRange(location: 0, length: (token as NSString).length)) != nil ? token : "[removido]"
        last = m.range.location + m.range.length
    }
    return out + ns.substring(from: last)
}

private func replace(_ re: NSRegularExpression, in s: String, with t: String) -> String {
    re.stringByReplacingMatches(in: s, range: NSRange(location: 0, length: (s as NSString).length), withTemplate: t)
}

/// Accepts the sign-in link printed by mm login only when it points to the
/// configured site, so "open the browser again" can never open another host.
func loginURL(from line: String, site: String) -> URL? {
    let t = line.trimmingCharacters(in: .whitespaces)
    guard t.hasPrefix("https://"), !t.contains(" "), let u = URLComponents(string: t), let s = URLComponents(string: site),
          u.scheme == "https", u.host?.lowercased() == s.host?.lowercased(), u.port == s.port, u.user == nil else { return nil }
    return u.url
}

// MARK: - Embedded package

struct EmbeddedManifest {
    var channel: String
    var site: String
    var version: String
    var assistants: [String: (file: String, sha256: String)]
}

/// Loads manifest.json from the bundle and checks it against the hash
/// compiled into the binary, then each assistant against the manifest.
/// Any mismatch means the package was altered: nothing is executed.
func loadPackage(resources: URL, manifestSHA256: String, channel: String) throws -> EmbeddedManifest {
    let data = try Data(contentsOf: resources.appendingPathComponent("manifest.json"))
    guard sha256Hex(data) == manifestSHA256,
          let root = try JSONSerialization.jsonObject(with: data) as? [String: Any],
          root["schema"] as? String == "megamind.installer.v1", root["platform"] as? String == "macos-arm64",
          root["channel"] as? String == channel, let site = root["site"] as? String, site.hasPrefix("https://"),
          let version = root["version"] as? String, let list = root["assistants"] as? [String: [String: String]] else {
        throw InstallerError.invalid("manifest")
    }
    var m = EmbeddedManifest(channel: channel, site: site, version: version, assistants: [:])
    for mode in modes {
        guard let a = list[mode], let file = a["file"], file == mode + ".sh", let sha = a["sha256"] else {
            throw InstallerError.invalid("manifest")
        }
        m.assistants[mode] = (file, sha)
    }
    for mode in modes { _ = try assistant(m, mode: mode, resources: resources) }
    return m
}

/// Returns the verified bytes of one assistant; re-read on every run.
func assistant(_ m: EmbeddedManifest, mode: String, resources: URL) throws -> Data {
    guard let a = m.assistants[mode] else { throw InstallerError.invalid(mode) }
    let data = try Data(contentsOf: resources.appendingPathComponent("assistants").appendingPathComponent(a.file))
    guard sha256Hex(data) == a.sha256 else { throw InstallerError.invalid(mode) }
    return data
}

// MARK: - Running the assistant and mm login

struct Paths {
    var home: URL
    var mm: URL { home.appendingPathComponent(".local/bin/mm") }
    var support: URL { home.appendingPathComponent("Library/Application Support/Megamind Instalador") }
    var logs: URL { home.appendingPathComponent("Library/Logs/Megamind") }
}

/// Minimal, fixed environment: nothing inherited can redirect downloads or
/// change the assistant's behaviour (DYLD_*, HERDR_*, AGENT_VERSION…).
func baseEnvironment(home: URL, tmp: URL, inherited: [String: String]) -> [String: String] {
    var env = ["HOME": home.path, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "TMPDIR": tmp.path + "/", "LANG": "pt_BR.UTF-8"]
    for k in ["USER", "LOGNAME", "SHELL"] { if let v = inherited[k] { env[k] = v } }
    return env
}

func assistantEnvironment(base: [String: String], result: URL, check: Bool, consent: [String]) -> [String: String] {
    var env = base
    env["MEGAMIND_SETUP_UI"] = "native"
    env["MEGAMIND_SETUP_RESULT"] = result.path
    if check { env["MEGAMIND_SETUP_CHECK"] = "1" }
    if !consent.isEmpty { env["MEGAMIND_SETUP_CONSENT"] = consent.joined(separator: ",") }
    return env
}

/// Private working directory for one run (0700), removed afterwards.
func makeWorkDir() throws -> URL {
    let dir = FileManager.default.temporaryDirectory.appendingPathComponent("megamind-instalador-" + UUID().uuidString)
    try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
    return dir
}

/// Runs a child process with stdin closed, streaming merged output by line.
final class Child {
    private let process = Process()
    private var buffer = Data()
    private let lock = NSLock()

    init(executable: URL, arguments: [String], environment: [String: String], directory: URL) {
        process.executableURL = executable
        process.arguments = arguments
        process.environment = environment
        process.currentDirectoryURL = directory
        process.standardInput = FileHandle.nullDevice
    }

    /// onLine runs on a background queue; onExit once, after the output was
    /// delivered — or at most 3 s after exit if a leftover grandchild keeps
    /// the pipe open, so the window never waits forever.
    func start(onLine: @escaping (String) -> Void, onExit: @escaping (Int32) -> Void) throws {
        let pipe = Pipe()
        process.standardOutput = pipe
        process.standardError = pipe
        let eof = DispatchSemaphore(value: 0)
        let reader = pipe.fileHandleForReading
        // Strong capture on purpose: the handler owns the Child until EOF.
        reader.readabilityHandler = { h in
            let chunk = h.availableData
            if chunk.isEmpty {
                h.readabilityHandler = nil
                self.flush(onLine, final: true)
                eof.signal()
                return
            }
            self.lock.lock(); self.buffer.append(chunk); self.lock.unlock()
            self.flush(onLine, final: false)
        }
        process.terminationHandler = { p in
            DispatchQueue.global().async {
                if eof.wait(timeout: .now() + 3) == .timedOut {
                    reader.readabilityHandler = nil
                    self.flush(onLine, final: true)
                }
                onExit(p.terminationStatus)
            }
        }
        try process.run()
        // Our copy of the write end must be closed or EOF never arrives.
        try? pipe.fileHandleForWriting.close()
    }

    private func flush(_ onLine: (String) -> Void, final: Bool) {
        lock.lock()
        var lines: [String] = []
        while let i = buffer.firstIndex(of: 0x0A) {
            lines.append(String(decoding: buffer[buffer.startIndex..<i], as: UTF8.self))
            buffer.removeSubrange(buffer.startIndex...i)
        }
        if final && !buffer.isEmpty {
            lines.append(String(decoding: buffer, as: UTF8.self))
            buffer.removeAll()
        }
        lock.unlock()
        lines.forEach { onLine($0.replacingOccurrences(of: "\r", with: "")) }
    }

    func terminate() {
        if process.isRunning { process.terminate() }
    }
}

// MARK: - Log

/// Redacted log, rotated once per launch. Never receives mm login output.
final class Log {
    private let url: URL
    private let home: String
    private var lines: [String] = []
    private let lock = NSLock()

    init(dir: URL, home: String) {
        url = dir.appendingPathComponent("Instalador.log")
        self.home = home
        let fm = FileManager.default
        try? fm.createDirectory(at: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let old = dir.appendingPathComponent("Instalador.1.log")
        try? fm.removeItem(at: old)
        try? fm.moveItem(at: url, to: old)
        fm.createFile(atPath: url.path, contents: nil, attributes: [.posixPermissions: 0o600])
    }

    @discardableResult
    func write(_ raw: String) -> String {
        let line = redact(raw, home: home)
        lock.lock()
        lines.append(line)
        if let h = try? FileHandle(forWritingTo: url) {
            h.seekToEndOfFile()
            h.write((line + "\n").data(using: .utf8)!)
            try? h.close()
        }
        lock.unlock()
        return line
    }

    var text: String {
        lock.lock(); defer { lock.unlock() }
        return lines.joined(separator: "\n")
    }
}
