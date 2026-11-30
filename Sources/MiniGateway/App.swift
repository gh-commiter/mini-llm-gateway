import CryptoKit
import AppKit
import ApplicationServices
import os
import RouterCore
import Security
import ServiceManagement
import SwiftUI
import UserNotifications

// Izvorni jezik vmesnika je angleščina; prevodi so v Resources/Localizable.xcstrings.

@main
struct MiniGatewayApp: App {
    @NSApplicationDelegateAdaptor private var delegate: AppDelegate
    @StateObject private var state = AppState()

    /// brew uninstall --zap (Casks/mini-gateway.rb): »MiniGateway --zap« izbriše vnose aplikacije v Keychainu (le ona jih
    /// izbriše brez vprašanja Keychaina; nikoli CLI security) in zagon ob prijavi, nato konča. Najprej vpraša (privzeto
    /// Prekliči); izhod 1, če uporabnik prekliče ali še teče drug primerek aplikacije (brew ga prej zapre).
    init() {
        guard CommandLine.arguments.dropFirst().first == "--zap" else { return }
        let me = ProcessInfo.processInfo.processIdentifier
        if NSRunningApplication.runningApplications(withBundleIdentifier: Bundle.main.bundleIdentifier ?? "dev.trojar.minigateway")
            .contains(where: { $0.processIdentifier != me }) {
            FileHandle.standardError.write(Data("Mini Gateway is still running: quit it first\n".utf8))
            exit(1)
        }
        NSApplication.shared.setActivationPolicy(.accessory)
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.alertStyle = .critical
        alert.messageText = String(localized: "Remove Mini Gateway's keys and login item?")
        alert.informativeText = String(localized: "This deletes the gateway token, the gateway key, the admin secret and the provider keys from your Keychain, and the start at login. Clients then need a new token.")
        alert.addButton(withTitle: String(localized: "Cancel"))  // prvi gumb: privzet (Return)
        alert.addButton(withTitle: String(localized: "Remove")).hasDestructiveAction = true
        alert.buttons[0].keyEquivalent = "\r"
        alert.buttons[1].keyEquivalent = ""
        guard alert.runModal() == .alertSecondButtonReturn else { exit(1) }
        try? SMAppService.mainApp.unregister()
        exit(Keychain().deleteAll() ? 0 : 1)
    }

    var body: some Scene {
        MenuBarExtra {
            MenuView().environmentObject(state)
        } label: {
            Image(nsImage: menuBarImage(listening: state.running, active: state.inflight.count, waiting: state.pending.count))
        }
        // Običajno okno (ne scena Settings, ki sredini orodno vrstico): puščici in naslov levo kot v System Settings.
        Window("Settings", id: "settings") {
            SettingsView().environmentObject(state)
        }
        .windowResizability(.contentMinSize)
        .defaultPosition(.top)  // kot okno nastavitev; nato si macOS zapomni položaj
        .defaultSize(width: 980, height: 680)
        .windowToolbarStyle(.unified)
        .commands { CommandGroup(replacing: .appSettings) { SettingsMenuItem() } }
        Window("Activity", id: "activity") {
            ActivityView().environmentObject(state)
        }
    }
}

/// Ikona menijske vrstice: znak routerja, ob tekočih zahtevah še kovanček s številom (številka sredinsko).
/// Ena slika (template), ker menijska vrstica sestavljenih oznak SwiftUI ne izriše zanesljivo.
@MainActor
/// Ikona v menijski vrstici: število dejavnih zahtev in značka za naprave, ki čakajo na odobritev (kot pladenj na Windows).
func menuBarImage(listening: Bool, active: Int, waiting: Int = 0) -> NSImage {
    let cfg = NSImage.SymbolConfiguration(pointSize: 14, weight: .regular)
    let icon = NSImage(systemSymbolName: listening ? "arrow.triangle.branch" : "exclamationmark.triangle",
                       accessibilityDescription: "Mini Gateway")?.withSymbolConfiguration(cfg) ?? NSImage()
    var parts = [icon]
    if active > 0 {
        parts.append(NSImage(systemSymbolName: active <= 50 ? "\(active).circle.fill" : "ellipsis.circle.fill",
                             accessibilityDescription: nil)?.withSymbolConfiguration(cfg) ?? NSImage())
    }
    if waiting > 0 {
        parts.append(NSImage(systemSymbolName: "person.crop.circle.badge.questionmark", accessibilityDescription: nil)?.withSymbolConfiguration(cfg) ?? NSImage())
    }
    guard parts.count > 1 else { icon.isTemplate = true; return icon }
    let gap: CGFloat = 3, h = parts.map(\.size.height).max() ?? 0
    let width = parts.map(\.size.width).reduce(0, +) + gap * CGFloat(parts.count - 1)
    let image = NSImage(size: NSSize(width: width, height: h), flipped: false) { _ in
        var x: CGFloat = 0
        for p in parts {
            p.draw(in: NSRect(x: x, y: (h - p.size.height) / 2, width: p.size.width, height: p.size.height))
            x += p.size.width + gap
        }
        return true
    }
    image.isTemplate = true
    image.accessibilityDescription = "Mini Gateway, \(active) active" + (waiting > 0 ? ", \(waiting) waiting for approval" : "")
    return image
}

@MainActor
final class AppState: ObservableObject {
    private let allowedFolders = AllowedFolders()
    func refusedFolders(_ roots: String) -> [String] { allowedFolders.refused(roots) }
    @Published var config = RouterConfig.load()
    @Published var status = String(localized: "Stopped")
    @Published var running = false
    /// Zgodovina (Activity): le metapodatki zahtev, nikoli vsebina; ohrani se ob ponovnem zagonu.
    @Published var logs: [RequestLog] = AppState.loadLogs() {
        didSet { try? JSONEncoder().encode(logs).write(to: Self.logsFile, options: .atomic) }
    }
    static let logsFile = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        .appendingPathComponent("Mini Gateway/activity.json")
    static func loadLogs() -> [RequestLog] {
        (try? JSONDecoder().decode([RequestLog].self, from: Data(contentsOf: logsFile))) ?? []
    }
    @Published var pending: [DeviceLog.Pending] = []  // naprave, ki čakajo na odobritev (Router.deviceLog)

    /// Tekoče zahteve modelom (najnovejša zgoraj), z zadnjim korakom agenta.
    struct Running: Identifiable { let id: String; let time: Date; let model: String; var step: String? }
    @Published var inflight: [Running] = []
    let keychain = Keychain()
    /// This gateway's own public key and port as the upstream host needs them (an upstream must be another gateway).
    final class OwnGateway: @unchecked Sendable {
        private let lock = NSLock()
        private var key: Data?, port: UInt16 = 0
        func set(key: Data?, port: UInt16) { lock.lock(); self.key = key; self.port = port; lock.unlock() }
        func get() -> (key: Data?, port: UInt16) { lock.lock(); defer { lock.unlock() }; return (key, port) }
    }
    let ownGateway = OwnGateway()
    /// 0.6.0: the helper that hosts the project core; lives as long as the app (a router restart does not restart it).
    /// Its store is <Application Support>/Mini Gateway/core (0700); missing binary = project routes answer 503.
    let core: CoreHelper
    nonisolated(unsafe) static var coreHelper: CoreHelper?  // for applicationWillTerminate
    /// The timer of the automatic upstream push (docs/gateway.md): asks the helper's upstream lane for the next due link; stopped when the app quits.
    nonisolated(unsafe) static var upstreamAuto: UpstreamAutoDriver?
    /// The transport of the admin panels (docs/plans/plugin-panels-design.md): the core's admin routes through the helper in the owner's
    /// context, GET /devices from the app's own device list. Nothing else.
    var panelSend: PanelSend {
        PanelTransport.send(core: core, devices: { [self] in await MainActor.run { self.config.devices.map { ($0.id, $0.name) } } })  // AppState lives as long as the app
    }
    private var server: RouterServer?
    private let log = Logger(subsystem: "dev.trojar.minigateway", category: "app")

    init() {
        let marks = ConfigMarks()
        core = CoreHelper(binary: CoreHelper.bundled(), store: CoreHelper.defaultStore, marks: marks)
        marks.state = self
        Self.coreHelper = core
        // The upstream gateway (docs/gateway.md): the helper has no network and no Keychain, so this app does the work for it. The
        // Keychain items are the provider keys' service; the own key and port are filled in by start() (a thread-safe box).
        let own = ownGateway
        let helper = core
        let driver = UpstreamAutoDriver(call: { await helper.call(context: .admin, request: CoreRequest(method: "POST", path: "/upstream-auto")) })
        Self.upstreamAuto = driver
        core.callouts = UpstreamHost(secrets: keychain, ownKey: { own.get().key }, ownPort: { own.get().port }, clientInfo: "gateway, minigw " + MenuView.version)
        for (folder, real) in config.claudeCLI.recordFolders() {  // M2: stara nastavitev brez zapisov: enkrat zapiši trenutno stanje
            log.notice("recorded \(folder, privacy: .public) -> \(real, privacy: .public)")
        }
        config.save()  // starejši JSON blob v preferences → berljiva struktura
        Router.history.load(GatewayHistory.defaultFile)  // zadnji stik, priklopi naprav in seje (state.json)
        Router.deviceLog.onChange = { [weak self] in
            Task { @MainActor in self?.pendingChanged(Router.deviceLog.pending) }
        }
        allowedFolders.onAdopt = { [weak self] folder, rec in  // B2: a record without identity adopts it at the first use; saved with the settings
            Task { @MainActor in
                guard let self, var old = self.config.claudeCLI.allowedRecords[folder], old.ino == 0 else { return }
                old.volume = rec.volume
                old.ino = rec.ino
                self.config.claudeCLI.allowedRecords[folder] = old
                self.config.save()
            }
        }
        UsageLoss.attach(file: Self.logsFile.deletingLastPathComponent().appendingPathComponent("usage-lost.json"))  // events lost with the app: a gap at the next ready
        ShareHub.cleanupStale()
        do { try CoreHelper.prepareStoreFolder(CoreHelper.defaultStore); core.start(); Self.upstreamAuto?.start() } catch {
            log.error("core folder: \(error.localizedDescription, privacy: .public): project routes answer 503")  // no helper without its private folder
        }
        keychain.delete("copilot-token")  // #81 L1: žeton Copilot do 0.5.24 se ne uporablja več
        if ScratchOwner.claim(config.scratchURL, id: config.instanceID).isEmpty {  // N4: v mapi drugega prehoda nič
            NativeHub.cleanupStale(config.scratch("tmp").appendingPathComponent("native-markers"))  // označbe native po sesutju
            NativeHub.cleanupRunTemps(config.scratch("tmp"))  // začasne mape minigw run po sesutju
            Router.cleanupCrashReports(config.scratch("tmp"))  // #195: crash records of runs the app did not see to their end
            Worktree.prune(scratch: config.scratchURL)  // worktree: zrcala, ki jih 30 dni ni uporabil noben agent
            // Kloni prejšnjega zagona: le imena klonov (<lastnik>-<16 hex>[-ro].<n>), nikoli cela mapa.
            let runs = config.scratch("sync").appendingPathComponent("runs")
            for n in (try? FileManager.default.contentsOfDirectory(atPath: runs.path)) ?? []
            where n.range(of: #"^.+-[0-9a-f]{16}(-ro)?\.[0-9]+$"#, options: .regularExpression) != nil {
                try? FileManager.default.removeItem(at: runs.appendingPathComponent(n))
            }
        }
        start()
    }

    var token: String {
        if let t = keychain.get("inbound-token"), !t.isEmpty { return t }
        let t = Self.newToken()
        keychain.set("inbound-token", t)
        return t
    }

    /// 32 naključnih bajtov (CryptoKit; brez neprevrjenega rezultata SecRandomCopyBytes).
    static func random32() -> Data { SymmetricKey(size: .bits256).withUnsafeBytes { Data($0) } }

    static func newToken() -> String { Router.newToken() }

    /// Stalni ključ routerja za šifrirane povezave (Noise); ustvari ga aplikacija ob prvem zagonu.
    /// Nov ključ le, ko ga v Keychainu res ni; ob drugi napaki (zaklenjen keychain) brez šifriranih povezav,
    /// sicer bi zamenjava ključa odklopila vse odjemalce.
    lazy var routerKey: Curve25519.KeyAgreement.PrivateKey? = {
        let (v, st) = keychain.lookup("router-key")
        if st == errSecSuccess, let b = v.flatMap({ Data(base64Encoded: $0) }),
           let k = try? Curve25519.KeyAgreement.PrivateKey(rawRepresentation: b) { return k }
        guard st == errSecItemNotFound else {
            log.error("gateway key unavailable (\(st)); encrypted connections off")
            return nil
        }
        let k = Noise.newKey()
        keychain.set("router-key", k.rawRepresentation.base64EncodedString())
        return k
    }()

    /// Kar kopira »Copy Token«: žeton in javni ključ routerja (minigw z drugega Maca z njim preveri router).
    var connectToken: String { token + (routerKey.map { "#" + Noise.base64url($0.publicKey.rawRepresentation) } ?? "") }

    /// Skrivnost skrbniškega API (docs/admin-api.md) v Keychainu aplikacije, ne v datoteki: agenti Codex
    /// berejo datoteke povsod, Keychaina ne. Po žici gre le dokaz MGW-Admin, nikoli ona.
    lazy var adminSecret: String = {
        if let o = adminItem.lookup("admin").value.flatMap({ try? JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any] }),
           let s = o["secret"] as? String, s.count >= 43 { return s }
        if let v = keychain.lookup("admin-secret").value, v.count >= 43 { return v }  // razvojna različica 3c
        return Noise.base64url(Self.random32())
    }()

    /// Vnos »admin« le v prijavnem keychainu (glej Keychain.loginOnly).
    let adminItem = Keychain(loginOnly: true)

    /// Vnos »admin« v Keychainu aplikacije: skrivnost, vrata in javni ključ routerja. minigw router iz njega izve, s kom
    /// govori (ne iz datoteke ali spremenljivk okolja, ki bi jih lahko podtaknil drug proces). Zapis le ob spremembi.
    private func writeAdminItem() {
        guard let k = routerKey, let d = try? JSONSerialization.data(withJSONObject: [
            "secret": adminSecret, "port": Int(config.port), "key": Noise.base64url(k.publicKey.rawRepresentation),
        ], options: [.sortedKeys]) else { return }
        let s = String(decoding: d, as: UTF8.self)
        // ACL zaupa tudi minigw (po podpisu, glej Keychain.setShared); star vnos (le aplikacija) zapiše znova enkrat.
        if CLITool.helperSignedByUs && !adminItem.isShared("admin") {
            adminItem.setShared("admin", s, trusting: [CLITool.helper.path])
        } else if adminItem.lookup("admin").value != s { adminItem.set("admin", s) }
        if keychain.lookup("admin-secret").status == errSecSuccess { keychain.delete("admin-secret") }
        try? FileManager.default.removeItem(at: Self.logsFile.deletingLastPathComponent().appendingPathComponent("router.json"))
    }

    /// Skrbniški API spreminja iste nastavitve kot okno Settings (apply: shrani in znova zažene router).
    private func adminHooks() -> AdminHooks {
        var h = AdminHooks(secret: adminSecret, connect: connectToken, version: MenuView.version,
                       installed: { SMAppService.mainApp.status == .enabled },
                       setInstalled: { on in if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() } },
                       commit: { [self] f, keys in  // AppState živi ves čas aplikacije
                           try await MainActor.run {
                               var c = self.config
                               try f(&c)
                               for (account, key) in keys {  // ključi le po uspešni spremembi, pred ponovnim zagonom
                                   if let key { self.keychain.set(account, key) } else { self.keychain.delete(account) }
                               }
                               self.apply(c, revoke: false)  // a removed device is revoked by the admin route before it answers
                               return c
                           }
                       },
                       rotateToken: { [self] in
                           await MainActor.run {
                               self.regenerateToken()
                               return self.connectToken
                           }
                       },
                       peerCheck: { PeerProcess.refusal(peerPort: $0, routerPort: $1) })
        h.activity = { [self] in  // GET /activity (minigw gw settings → Activity)
            await MainActor.run { (requests: self.logs, inflight: self.inflight.map { ($0.id, $0.time, $0.model, $0.step) }) }
        }
        return h
    }

    func regenerateToken() {
        keychain.set("inbound-token", Self.newToken())
        restart()
    }

    func start() {
        ScratchOwner.claim(config.scratchURL, id: config.instanceID)  // N4: nova mapa po premiku ali prevzemu (Router zavrača)
        Router.history.prune(allowed: Set(config.devices.map(\.id)))  // odstranjena naprava: brez priklopov, seje označene
        let router = Router(config: config, token: token, secrets: keychain, onLog: { [weak self] entry in
            Task { @MainActor in
                guard let self else { return }
                self.logs = Array(([entry] + self.logs).prefix(500))
            }
        }, onDevice: { [weak self] device in
            Task { @MainActor in self?.seen(device) }
        }, onActivity: { [weak self] event in
            Task { @MainActor in
                guard let self else { return }
                switch event {
                case .started(let id, let time, let model): self.inflight.insert(Running(id: id, time: time, model: model), at: 0)
                case .step(let id, let text): if let i = self.inflight.firstIndex(where: { $0.id == id }) { self.inflight[i].step = text }
                case .finished(let id): self.inflight.removeAll { $0.id == id }
                }
            }
        }, admin: adminHooks(), core: core, allowedFolders: allowedFolders, labelLimits: labelLimits)
        writeAdminItem()
        Router.checkCrashGuard()  // #195: a missing guard is said once, not silently
        Task { await router.checkClaudeSandbox() }  // 0.6.0: the kernel layer under Claude CLI without local tools: checked now, not at the first request
        ownGateway.set(key: routerKey?.publicKey.rawRepresentation, port: UInt16(clamping: config.port))
        let s = RouterServer(router: router, key: routerKey)
        s.onState = { [weak self] state in
            Task { @MainActor in self?.show(state) }
        }
        do {
            try s.start()
            server = s
        } catch {
            log.error("start failed: \(error, privacy: .public)")
            show(.failed(error.localizedDescription))
        }
    }

    private func show(_ state: ServerState) {
        switch state {
        case .listening(let host, let port):
            running = true
            status = String(localized: "Listening on \(host):\(String(port))")  // port brez ločila tisočic
        case .failed(let message):
            running = false
            status = String(localized: "Error: \(message)")
        case .stopped:
            running = false
            status = String(localized: "Stopped")
        }
    }

    /// Končaj in znova odpri aplikacijo (nova instanca se zažene, ko se ta konča).
    func relaunch() {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/sh")
        p.arguments = ["-c", "while kill -0 \(ProcessInfo.processInfo.processIdentifier) 2>/dev/null; do sleep 0.2; done; /usr/bin/open \"$0\"",
                       Bundle.main.bundlePath]
        try? p.run()
        AppDelegate.quitRequested = true
        NSApp.terminate(nil)
    }

    /// The label worker's hourly cap and sample slot: one per app, so that a new Router (a settings change) does not get a fresh cap.
    let labelLimits = LabelLimits()

    func restart() {
        server?.stop()
        server?.router.stopLabels()  // the old worker is stopped and drained (stop waits for its calls) BEFORE the new one exists
        server = nil
        start()
    }

    /// Nova naprava se doda v nastavitve brez ponovnega zagona (Siri zanjo ostane izklopljena, dokler je ne vklopiš).
    /// Ime dovoljene naprave, ki ga (dodana le z ID-jem) še nima. Zadnji stik: Router.deviceLog.lastSeen. Nova naprava
    /// čaka na odobritev (Router.deviceLog), ne doda se več sama.
    private func seen(_ d: Noise.Device) {
        guard let i = config.devices.firstIndex(where: { $0.id == d.id }) else { return }
        if config.devices[i].name.isEmpty, !d.name.isEmpty {
            config.devices[i].name = d.name
            config.save()
        }
    }

    /// Nova čakajoča naprava: obvestilo (dovoljenje ob prvi; brez njega ostane značka v menijski vrstici).
    private func pendingChanged(_ now: [DeviceLog.Pending]) {
        let before = Set(pending.map(\.id))
        pending = now
        let fresh = now.filter { !before.contains($0.id) }
        guard !fresh.isEmpty else { return }
        let center = UNUserNotificationCenter.current()
        center.requestAuthorization(options: [.alert, .sound]) { granted, _ in
            guard granted else { return }
            for p in fresh {
                let n = UNMutableNotificationContent()
                n.title = String(localized: "Device waiting for approval")
                n.body = "\(p.name.isEmpty ? "—" : p.name) · \(p.id.prefix(16))… · \(p.address)"
                center.add(UNNotificationRequest(identifier: "pending-" + p.id, content: n, trigger: nil))
            }
        }
    }

    /// Naprava z istim imenom kot dovoljena: opozorilo ob odobritvi (ime je le oznaka, primerjaj ID).
    func nameTaken(_ p: DeviceLog.Pending) -> Bool {
        !p.name.isEmpty && config.devices.contains { $0.id != p.id && $0.name.caseInsensitiveCompare(p.name) == .orderedSame }
    }

    func allow(_ p: DeviceLog.Pending, name: String? = nil) {
        var c = config
        let n = Noise.cleanName(name ?? p.name)
        if !c.devices.contains(where: { $0.id == p.id }) { c.devices.append(DeviceConfig(id: p.id, name: n.isEmpty ? p.name : n)) }
        Router.deviceLog.removePending(p.id)
        apply(c)
    }

    func reject(_ p: DeviceLog.Pending) { Router.deviceLog.removePending(p.id) }

    /// N4: Take over iz Settings po isti poti kot skrbniški API (sprememba nastavitev na glavni niti, nato ponovni zagon
    /// routerja), zapisano tudi v Activity. Vrne napako ali nil.
    func takeScratch(_ name: String?) async -> String? {
        if await Router.scratchInUse() {
            return String(localized: "minigw sessions or agents are active. Take over the scratch folder when no minigw session runs.")
        }
        let start = Date()
        var c = config
        var status = 200, failure: String?
        do { _ = try ScratchOwner.take(&c, name: name); apply(c) } catch let e as ScratchOwner.TakeError {
            (status, failure) = (e.status, e.message)
        } catch { (status, failure) = (500, error.localizedDescription) }
        logs = Array(([RequestLog(time: start, method: "POST", path: "/general/scratch/take", model: nil, provider: "settings",
                                  status: status, ms: Int(Date().timeIntervalSince(start) * 1000))] + logs).prefix(500))
        return failure
    }

    /// Every removal of an approved device (Settings, the admin API and so the CLI) ends here: the pending mark is saved with the
    /// removal itself, then the core epoch goes up (CoreHelper.revoke, called by the admin route before it answers; for the other
    /// paths `revoke` is true and it follows at once). A helper that is down keeps the mark; reconcile does it at the next ready.
    func apply(_ c: RouterConfig, revoke: Bool = true) {
        let marked = RouterConfig.markingRemovals(c, old: config)  // durable with the removal itself
        var c = marked.config
        let removed = marked.removed
        c.claudeCLI.recordFolders()  // M2: nova mapa dobi zapis; obstoječi ostanejo
        config = c
        c.save()
        restart()
        if revoke && !removed.isEmpty { Task { _ = await core.flush() } }
    }

    func markRevocation(_ device: String) {
        guard !config.pendingRevocations.contains(device) else { return }
        config.pendingRevocations.append(device)
        config.save()
    }

    func clearRevocations(_ devices: [String]) {
        guard config.pendingRevocations.contains(where: devices.contains) else { return }
        config.pendingRevocations.removeAll { devices.contains($0) }
        config.save()
    }
}

/// The pending device revocations live in the app's config (RouterConfig.pendingRevocations).
final class ConfigMarks: CoreRevocationMarks, @unchecked Sendable {
    nonisolated(unsafe) weak var state: AppState?
    func list() async -> [String] { await MainActor.run { state?.config.pendingRevocations ?? [] } }
    func add(_ device: String) async { await MainActor.run { state?.markRevocation(device) } }
    func clear(_ devices: [String]) async { await MainActor.run { state?.clearRevocations(devices) } }
}

/// ⌘, v meniju aplikacije (prej ga je dala scena Settings).
struct SettingsMenuItem: View {
    @Environment(\.openWindow) private var openWindow
    var body: some View {
        Button("Settings…") { openWindow(id: "settings"); bringToFront("settings") }.keyboardShortcut(",")
    }
}

struct MenuView: View {
    static let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "?"
    static let build = Bundle.main.object(forInfoDictionaryKey: "MGCommit") as? String ?? "?"  // commit (build.sh)
    @EnvironmentObject var state: AppState
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        Text(verbatim: state.status)
        Text("Version \(Self.version) (\(Self.build))")
        Divider()
        ForEach(state.inflight) { r in
            Text(verbatim: "⏳ \(r.model)  \(Duration.seconds(Int(Date().timeIntervalSince(r.time))).formatted(.time(pattern: .minuteSecond)))"
                 + (r.step.map { "  · \($0.prefix(60))" } ?? ""))
        }
        if state.logs.isEmpty && state.inflight.isEmpty {
            Text("No requests")
        } else {
            ForEach(state.logs.prefix(10)) { l in
                Text(verbatim: "\(l.time.formatted(date: .omitted, time: .standard))  \(l.status)  \(l.model ?? l.path)  \(l.ms) ms")
            }
        }
        Button("Activity…") {
            openWindow(id: "activity")
            bringToFront("activity")
        }
        if !state.pending.isEmpty {  // kot pladenj na Windows: odobritev ali zavrnitev iz menija
            Divider()
            Menu("Waiting for approval (\(state.pending.count))") {
                ForEach(state.pending) { p in
                    Menu {
                        Button("Allow") { state.allow(p) }
                        Button("Reject") { state.reject(p) }
                    } label: {
                        Text(verbatim: (state.nameTaken(p) ? "⚠︎ " : "") + "\(p.name.isEmpty ? "—" : p.name) · \(p.id.prefix(16))… · \(p.address)"
                             + (p.client.isEmpty ? "" : " · \(p.client)"))
                    }
                }
            }
        }
        Divider()
        Button("Copy Token") {
            NSPasteboard.general.clearContents()
            NSPasteboard.general.setString(state.connectToken, forType: .string)
        }
        Button("Settings…") {
            openWindow(id: "settings")
            bringToFront("settings")
        }
        Button("Quit") {
            AppDelegate.quitRequested = true
            NSApp.terminate(nil)
        }
    }
}

struct ActivityView: View {
    @EnvironmentObject var state: AppState
    @State private var filter = ""

    private var rows: [RequestLog] {
        guard !filter.isEmpty else { return state.logs }
        return state.logs.filter {
            [$0.model, $0.provider, $0.method, $0.path, String($0.status)].compactMap { $0 }
                .joined(separator: " ").localizedCaseInsensitiveContains(filter)
        }
    }

    var body: some View {
        VStack(spacing: 0) {
            if !state.inflight.isEmpty {
                // Tekoče zahteve: čas se osveži vsako sekundo, korak agenta sproti.
                TimelineView(.periodic(from: .now, by: 1)) { ctx in
                    VStack(alignment: .leading, spacing: 4) {
                        ForEach(state.inflight) { r in
                            HStack(spacing: 8) {
                                ProgressView().controlSize(.small)
                                Text(verbatim: r.model).fontWeight(.medium)
                                Text(verbatim: Duration.seconds(Int(ctx.date.timeIntervalSince(r.time))).formatted(.time(pattern: .minuteSecond)))
                                    .monospacedDigit().foregroundStyle(.secondary)
                                Text(verbatim: r.step ?? String(localized: "Working…")).lineLimit(1).truncationMode(.middle)
                                    .foregroundStyle(.secondary)
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(10)
                }
                Divider()
            }
            table
        }
    }

    private var table: some View {
        Table(rows) {
            TableColumn("Time") { Text($0.time.formatted(date: .abbreviated, time: .standard)) }
            TableColumn("Status") { Text(verbatim: String($0.status)).foregroundStyle($0.status < 400 ? Color.primary : Color.red) }
            TableColumn("Model") { Text(verbatim: $0.model ?? "–") }
            TableColumn("Provider") { Text(verbatim: $0.provider ?? "–") }
            TableColumn("Path") { Text(verbatim: "\($0.method) \($0.path)") }
            TableColumn("Duration") { Text(verbatim: "\($0.ms) ms") }
        }
        .searchable(text: $filter)
        .toolbar { Button("Clear") { state.logs = [] } }
        .frame(minWidth: 760, minHeight: 360)
    }
}

/// Okno za izbiro ne sprejme datoteke, ki ni Claude Code (sporočilo pokaže sam NSOpenPanel).
final class ClaudePanelValidator: NSObject, NSOpenSavePanelDelegate {
    func panel(_ sender: Any, validate url: URL) throws {
        if case .failure(let e) = ClaudeCLI.validate(url.path) {
            throw NSError(domain: "MiniGateway", code: 1, userInfo: [NSLocalizedDescriptionKey: String(localized: "Invalid: \(e.message)")])
        }
    }
}

/// Aplikacija živi le v menijski vrstici (.accessory), zato je macOS ne aktivira: okno bi bilo
/// spredaj, a neaktivno, s sivimi kontrolniki. Dokler je odprto okno Settings ali Activity,
/// je aplikacija navadna (.regular, z Dockom); ko se zadnje zapre, se vrne v menijsko vrstico.
@MainActor
func bringToFront(_ match: String) {
    NSApp.setActivationPolicy(.regular)
    Task { @MainActor in
        for _ in 0..<20 {  // SwiftUI okno ustvari z zamikom
            if let w = appWindows().first(where: { $0.identifier?.rawValue.localizedCaseInsensitiveContains(match) == true }), w.isVisible {
                NSApp.activate()
                w.makeKeyAndOrderFront(nil)
                w.orderFrontRegardless()
                returnToMenuBarWhenClosed(w)
                return
            }
            try? await Task.sleep(for: .milliseconds(50))
        }
    }
}

/// Cmd+Q na oknu Settings/Activity zapre le okna (router teče naprej v menijski vrstici);
/// aplikacijo ustavi samo »Quit« v meniju menijske vrstice ali odjava/izklop sistema.
final class AppDelegate: NSObject, NSApplicationDelegate {
    @MainActor static var quitRequested = false

    /// Posnetki zaslona za README: le ob zagonu z MG_SNAPSHOT_DIR; obvestilo »dev.trojar.minigateway.snapshot«
    /// z imenom zapiše vidno okno nastavitev v to mapo (lastno okno, brez dovoljenja za snemanje zaslona).
    @MainActor
    func applicationDidFinishLaunching(_ notification: Notification) {
        guard let dir = ProcessInfo.processInfo.environment["MG_SNAPSHOT_DIR"] else { return }
        DistributedNotificationCenter.default().addObserver(forName: .init("dev.trojar.minigateway.snapshot"),
                                                            object: nil, queue: .main) { n in
            let name = String((n.object as? String ?? "settings").filter { $0.isLetter || $0.isNumber || $0 == "-" }.prefix(40))
            MainActor.assumeIsolated {
                guard let w = NSApp.windows.first(where: { $0.isVisible && $0.styleMask.contains(.titled) }),
                      let view = w.contentView?.superview ?? w.contentView,
                      let rep = view.bitmapImageRepForCachingDisplay(in: view.bounds) else { return }
                view.cacheDisplay(in: view.bounds, to: rep)
                try? rep.representation(using: .png, properties: [:])?
                    .write(to: URL(fileURLWithPath: dir).appendingPathComponent(name + ".png"))
            }
        }
    }

    func applicationWillTerminate(_ notification: Notification) {
        UsageLoss.persistPendingAtQuit()  // events still queued are lost with the app: the next start reports them as a gap
        AppState.upstreamAuto?.stop()  // no automatic push while the app is shutting down
        AppState.coreHelper?.stop()  // the helper sees EOF and exits; it also exits by itself when the app dies
    }

    @MainActor
    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        // Quit Apple event (odjava, Dock, osascript) = pravi izhod; Cmd+Q iz menija nima Apple eventa.
        let event = NSAppleEventManager.shared().currentAppleEvent
        let systemQuit = event?.eventClass == AEEventClass(kCoreEventClass) && event?.eventID == AEEventID(kAEQuitApplication)
        if Self.quitRequested || systemQuit || !appWindows().contains(where: \.isVisible) {
            Router.history.save()
            return .terminateNow
        }
        appWindows().forEach { $0.close() }
        NSApp.setActivationPolicy(.accessory)
        return .terminateCancel
    }
}

/// Okni Settings in Activity (ne meni v menijski vrstici).
@MainActor
func appWindows() -> [NSWindow] {
    NSApp.windows.filter { w in ["Settings", "activity"].contains { w.identifier?.rawValue.localizedCaseInsensitiveContains($0) == true } }
}

@MainActor private var watchedWindows = Set<ObjectIdentifier>()

@MainActor
private func returnToMenuBarWhenClosed(_ w: NSWindow) {
    guard watchedWindows.insert(ObjectIdentifier(w)).inserted else { return }
    NotificationCenter.default.addObserver(forName: NSWindow.willCloseNotification, object: w, queue: .main) { _ in
        DispatchQueue.main.async {  // po zaprtju je okno že nevidno
            MainActor.assumeIsolated {
                if !appWindows().contains(where: \.isVisible) { NSApp.setActivationPolicy(.accessory) }
            }
        }
    }
}

