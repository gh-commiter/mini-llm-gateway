import CryptoKit
import Foundation
import FoundationModels
import os

public struct RequestLog: Sendable, Identifiable, Codable {
    public var id = UUID()
    public let time: Date
    public let method: String
    public let path: String
    public let model: String?
    public let provider: String?
    public let status: Int
    public let ms: Int
    public var bytes: Int?          // velikost telesa zahteve (od 0.5.21; starejši activity.json nima)
    public var device: String?      // ID naprave, kot v zgodovini sej
    public var deviceName: String?

    public init(time: Date, method: String, path: String, model: String?, provider: String?, status: Int, ms: Int) {
        (self.time, self.method, self.path, self.model, self.provider, self.status, self.ms) = (time, method, path, model, provider, status, ms)
    }
}

/// Tekoča zahteva za »Activity«: začetek, zadnji korak agenta (ukaz, datoteka), konec. Le metapodatki.
public enum Activity: Sendable {
    case started(id: String, time: Date, model: String)
    case step(id: String, text: String)
    case finished(id: String)
}

struct Route: Sendable {
    let provider: ProviderConfig
    let name: String      // ime v nastavitvah ali ID pri upstreamu
    let alias: String     // objavljeni ID (s predpono claude-)
    let upstream: String
    let window: Int?
    var price: PriceSnapshot? = nil
    var priceRefreshFailed = false
}

/// Overitev, usmerjanje po imenu modela in passthrough do zunanjih ponudnikov.
/// Brez vsebine zahtev v dnevnikih.
public final class Router: Sendable {
    let allowedFolders: AllowedFolders
    var checkedRoots: [String] { allowedFolders.folders(config.claudeCLI.allowedRoots, scratch: config.scratchURL) }
    public let config: RouterConfig
    let token: String
    let secrets: SecretStore
    let session: URLSession
    let onLog: @Sendable (RequestLog) -> Void
    let onDevice: @Sendable (Noise.Device) -> Void  // aplikacija doda novo napravo v nastavitve, beleži »zadnjič«
    let onActivity: @Sendable (Activity) -> Void
    let running = RunningRegistry()  // #131: the running requests per device (GET /minigw/v1/running)
    let admin: AdminHooks?  // skrbniški API (aplikacija); nil = ni ga
    let core: CoreHelper?  // 0.6.0: the helper that hosts the project core (CoreForward.swift); nil = every project route answers 503
    let quotaSender: UsageSender
    let usageSender: UsageSender  // 0.6.0: usage events to the helper, off the request path (UsageEvents.swift)
    let labels: LabelWorker?  // usage labels chosen by the on-device model (LabelWorker.swift); nil without a core. Idle unless the owner turned it on.
    let catalog: Catalog
    let probes = Probes()
    /// Zgodovina naprav in sej: Router.history (aplikacija); testi dajo svojo, da jih vzporedni testi ne motijo.
    let history: GatewayHistory
    /// #81: ~/.copilot/config.json uporabnika (kazalec na prijavo copilot login); testi dajo svojo v začasni mapi.
    let copilotConfig: URL
    static let log = Logger(subsystem: "dev.trojar.minigateway", category: "router")

    public init(config: RouterConfig, token: String, secrets: SecretStore,
                session: URLSession = Router.defaultSession,
                onLog: @escaping @Sendable (RequestLog) -> Void = { _ in },
                onDevice: @escaping @Sendable (Noise.Device) -> Void = { _ in },
                onActivity: @escaping @Sendable (Activity) -> Void = { _ in },
                admin: AdminHooks? = nil, core: CoreHelper? = nil, history: GatewayHistory = Router.history, copilotConfig: URL = Copilot.userConfig, allowedFolders: AllowedFolders = AllowedFolders(), labelLimits: LabelLimits = LabelLimits()) {
        self.core = core
        usageSender = UsageSender(core: core)
        quotaSender = UsageSender(core: core, quota: true)
        let sender = usageSender
        labels = core.map { c in
            LabelWorker(call: { name, body in let r = await c.internalCall(name, body); return (r.status, r.body) }, available: { AppleFM.isAvailable() },
                        backend: { system, user, ids in try await AppleFM.classify(system: system, user: user, ids: ids) },
                        beforeStore: { _ = await sender.flush(timeout: .seconds(2)) }, limits: labelLimits)
        }
        self.allowedFolders = allowedFolders
        allowedFolders.record(config.claudeCLI.allowedRoots, records: config.claudeCLI.allowedRecords)
        self.config = config
        self.copilotConfig = copilotConfig
        self.history = history
        self.admin = admin
        self.onDevice = onDevice
        let running = self.running
        self.onActivity = { event in
            if case .step(let id, let text) = event { running.step(id: id, text: text) }  // also the step hook of the stream
            onActivity(event)
        }
        self.token = token
        self.secrets = secrets
        self.session = session
        self.onLog = onLog
        Detected.start()  // programi agentov (zsh -lic) se iščejo na svoji niti, preden jih zahteva potrebuje
        // Brez ključa ponudnik ne deluje → kot izklopljen (ne objavi modelov, ne usmerja, ne poskuša odkrivanja).
        catalog = Catalog(providers: config.providers.filter { $0.enabled && !(secrets.get($0.id) ?? "").isEmpty },
                          secrets: secrets, session: session)
        let (catalog, cli, probes) = (self.catalog, config.claudeCLI, self.probes)
        Task {
            await catalog.refreshAll()  // odkrivanje modelov takoj ob vklopu/shranjevanju
            if cli.enabled {
                await probes.start("claude-cli") {
                    guard let exe = await ClaudeCLI.executable(cli.executable) else { return false }
                    return await offPool { if case .success = ClaudeCLI.validate(exe) { true } else { false } }
                }
            }
        }
        _ = checkedRoots  // M2: a folder that changed while the app was stopped is logged at start
    }

    deinit { labels?.stop() }

    /// A settings change replaces the Router: the app stops and drains the old one's label worker before the new Router (and worker) exists.
    public func stopLabels() { labels?.stop() }

    /// L1: provider requests never follow a redirect (the prompt body would go to a host the owner did not configure), as the Go clients.
    public static let defaultSession: URLSession = URLSession(configuration: providerConfiguration(proxy: true), delegate: Profiles.NoRedirect(), delegateQueue: nil)
    /// L2: for an http provider (private host, --insecure) the key must not pass through the system proxy in cleartext.
    static let noProxySession: URLSession = URLSession(configuration: providerConfiguration(proxy: false), delegate: Profiles.NoRedirect(), delegateQueue: nil)

    static func providerConfiguration(proxy: Bool) -> URLSessionConfiguration {
        let c = URLSessionConfiguration.ephemeral
        c.timeoutIntervalForRequest = 1800
        c.timeoutIntervalForResource = 3600
        if !proxy { c.connectionProxyDictionary = [:] }
        return c
    }

    /// The session for a request: the default one becomes the proxy-free one for an http URL; an injected session (tests) is kept.
    static func session(_ s: URLSession, for url: URL) -> URLSession {
        s === defaultSession && url.scheme?.lowercased() == "http" ? noProxySession : s
    }

    public func handle(_ req: HTTPRequest, writer: ResponseWriter) async {
        let start = Date()
        let rid = "req_" + UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
        if let d = req.device { onDevice(d) }
        let tracked = !CoreRoutes.isMachine(req) && req.method == "POST" && req.path.hasPrefix("/v1/messages") && !req.path.hasSuffix("/count_tokens")
        let trackedModel = tracked ? (try? JSONSerialization.jsonObject(with: req.body) as? [String: Any])?["model"] as? String : nil
        if let model = trackedModel {
            onActivity(.started(id: rid, time: start, model: Self.activityModel(model, status: 0)))
            running.start(id: rid, owner: RunningRegistry.owner(req), model: Self.activityModel(model, status: 0), folder: req.header("x-claude-mini-cwd") ?? "", at: start)
        }
        defer { if tracked { onActivity(.finished(id: rid)); running.finish(id: rid) } }
        let usage = tracked ? UsageWriter(writer) : nil
        let branch = RunBranch()  // veja izvajanja te zahteve (syncRun), za zgodovino seje
        let state = RequestState()  // 0.6.0: the project of this request and its usage event (ProjectRun.swift, UsageEvents.swift)
        let (status, model, provider) = await Self.$runBranch.withValue(branch) {
            await Self.$reqState.withValue(state) {
                if let trackedModel { await admitEvent(req, model: trackedModel, state: state) }
                return await route(req, rid: rid, writer: usage ?? writer)
            }
        }
        endEvent(state, status: status, usage: usage)
        writer.close()
        if let usage, let model {  // le zahteva, ki je prišla do modela (overjena, dovoljena naprava)
            await recordSession(req, model: model, status: status, took: Date().timeIntervalSince(start), usage: usage.usage, facts: branch, reasoning: state.reasoning)
        }
        let ms = Int(Date().timeIntervalSince(start) * 1000)
        let via = AgentRun.current.map { " via=" + $0.via } ?? ""  // L3: vprašal ga je agent tega prehoda
        Self.log.info("\(rid, privacy: .public)\(via, privacy: .public) \(req.method, privacy: .public) \(req.path.hasPrefix("/dav/") ? "/dav/…" : req.path, privacy: .public) model=\(model ?? "-", privacy: .public) provider=\(provider ?? "-", privacy: .public) status=\(status) \(ms)ms bytes=\(req.body.count)")
        if provider != "share" {  // brez prometa map v »Activity«
            var e = RequestLog(time: start, method: req.method, path: req.path, model: model.map { Self.activityModel($0, status: status) },
                               provider: provider, status: status, ms: ms)
            e.bytes = req.body.count
            // Naprava kot v recordSession: ime s seznama dovoljenih; neznana na loopbacku je ta računalnik.
            if let d = req.device, !RouterServer.isLoopback(req.peer) || config.devices.contains(where: { $0.id == d.id }) {
                e.device = d.id
                e.deviceName = config.devices.first { $0.id == d.id }?.name ?? d.name
            }
            onLog(e)
        }
    }

    /// Model za Activity: neznan (404) ali predolg niz odjemalca je »unknown« (kot M1 v sejah in minigw serve).
    static func activityModel(_ model: String, status: Int) -> String {
        status == 404 || model.utf8.count > 200 ? "unknown" : model
    }

    /// Zahteva za model v zgodovino seje (naprava, mapa in način iz glav in delitve; brez besedila), kot v minigw serve.
    /// `facts`: dejstva izvajanja: veja (worktree, native z git; nil = iz seje) in #46a omejitve, ki jih je izvajanje uporabilo.
    func recordSession(_ req: HTTPRequest, model: String, status: Int, took: TimeInterval, usage: (input: Int, output: Int),
                       facts: RunBranch? = nil, reasoning: String = "") async {
        var u = GatewayHistory.Use()
        u.session = req.header("x-claude-mini-session") ?? ""
        u.folder = req.header("x-claude-mini-cwd") ?? ""
        u.reasoning = reasoning
        u.role = GatewayHistory.role(req)
        u.via = AgentRun.current?.via ?? ""  // vgnezdeni klic: veriga iz izvajanja (nikoli iz glave), v seji klicatelja
        u.os = String(Noise.cleanName(req.header("x-minigw-client") ?? "").split(separator: ",").first ?? "")  // »macOS, minigw 0.5.18«
        u.model = status == 404 ? "unknown" : model  // M1: neznan ali zavrnjen model: stalno ime, ne niz odjemalca
        u.status = status; u.took = took; u.input = usage.input; u.output = usage.output
        // Naprava, ki ni na seznamu, na loopbacku je ta računalnik (sprejet brez odobritve), ne »odstranjena naprava«.
        if let d = req.device, !RouterServer.isLoopback(req.peer) || config.devices.contains(where: { $0.id == d.id }) {
            u.device = d.id
            u.deviceName = config.devices.first { $0.id == d.id }?.name ?? d.name
        }
        if !u.session.isEmpty {
            (u.mode, u.readOnly, u.branch) = await Self.shares.sessionMode(u.session, device: req.device?.id)
            if let branch = facts?.branch { u.branch = branch }
        }
        if let ro = facts?.readOnly {  // #46a: kar je izvajanje res uporabilo (tudi le branje brez pisanja v worktree, omejitev #45)
            u.readOnly = ro; u.cap = facts?.cap ?? ""
        } else {
            u.readOnly = u.readOnly || req.header("x-claude-mini-ro") == "1"  // tudi brez deljenja; vgnezdeni klic: AgentRun
        }
        u.tools = GatewayHistory.restrictions(model, config, readOnly: u.readOnly, tree: u.mode == "worktree" || u.mode == "native")  // veljavne omejitve (brez pisanja pri --minigw-ro)
        history.record(u)
    }

    /// Za napake, ki nastanejo že pri branju zahteve.
    public func reject(status: Int, message: String, writer: ResponseWriter) async {
        _ = await error(status, Self.errorType(status), message, rid: "req_parse", writer: writer)
        writer.close()
    }

    private func route(_ req: HTTPRequest, rid: String, writer: ResponseWriter) async -> (Int, String?, String?) {
        switch (req.method, req.path) {
        case ("GET", "/health/live"):
            return (await json(200, ["status": "ok"], rid: rid, writer: writer), nil, nil)
        case ("GET", "/health/ready"):
            guard RouterServer.isLoopback(req.peer) && Self.loopbackHost(req) || authorized(req) else {  // L2, #42: tudi Host loopback
                return (await json(200, ["status": "ok"], rid: rid, writer: writer), nil, nil)
            }
            var providers: [String: Bool] = [:]
            for (id, ok) in await catalog.status() { providers[id] = ok }
            if config.siri.enabled { providers["siri-ai"] = SiriAX.trusted(prompt: false) && SiriAX.isRunning() }
            var body: [String: Any] = ["status": "ok", "providers": providers]
            body["version"] = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String  // minigw plugin status
            return (await json(200, body, rid: rid, writer: writer), nil, nil)
        default:
            break
        }

        if CoreRoutes.isMachine(req) {
            return (await machineHTTP(req, rid: rid, writer: writer), nil, nil)
        }

        // Priklop mape odjemalca (mount_webdav na tem Macu): skrivnost v poti namesto žetona.
        if req.path.hasPrefix("/dav/") {
            guard RouterServer.isLoopback(req.peer) else {  // le lokalni mount_webdav
                try? await writer.write(HTTPResponse.head(status: 404, headers: [], contentLength: 0))
                return (404, nil, nil)
            }
            let secret = String(req.path.dropFirst(5).prefix { $0 != "/" })
            let peerPort = req.peerPort, port = config.port
            let peer = ShareHub.DAVPeer.process(find: { PeerProcess.pid(localPort: peerPort, remotePort: port) },
                                                owns: { PeerProcess.owns($0, localPort: peerPort, remotePort: port) })
            guard let r = await Self.shares.dav(secret: secret, method: req.method, path: req.path,
                                                headers: req.headers, body: req.body, peer: peer) else {
                try? await writer.write(HTTPResponse.head(status: 404, headers: [], contentLength: 0))
                return (404, nil, nil)
            }
            var headers = r.headers.map { ($0.key, $0.value) }
            let length = r.headers["Content-Length"] == nil ? r.body.count : nil
            if length == nil { headers = headers.filter { $0.0 != "Content-Length" } + [("Content-Length", r.headers["Content-Length"]!)] }
            try? await writer.write(HTTPResponse.head(status: r.status, headers: headers, contentLength: length) + r.body)
            return (r.status, nil, "share")
        }

        if req.path == Self.adminPrefix || req.path.hasPrefix(Self.adminPrefix + "/") {  // lastna skrivnost, ne žeton
            return (await adminHTTP(req, rid: rid, writer: writer), nil, "admin")
        }
        // 0.6.0: its own token, device and principal rules (CoreForward.swift); before the generic ones, as in Go (serve.go handle)
        if CoreRoutes.isMemberPath(req.path.removingPercentEncoding ?? req.path) {
            return (await memberHTTP(req, rid: rid, writer: writer), nil, nil)
        }
        if req.header(AgentRun.chainHeader) != nil, AgentRun.current == nil {  // veriga agentov je le v prehodu; od zunaj je ponarejena
            return (await error(400, "invalid_request_error", "The X-Minigw-Agent-Chain header is not accepted", rid: rid, writer: writer), nil, nil)
        }
        guard authorized(req) || localApp(req) else {
            return (await error(401, "authentication_error", "Invalid or missing token", rid: rid, writer: writer), nil, nil)
        }
        // Z drugega računalnika le dovoljena naprava (kot minigw serve); neznana čaka na odobritev. Brez ključa naprave
        // (minigw pred 0.4.4, nešifriran odjemalec) le pri praznem seznamu z allowAnyDevice (H1).
        if !RouterServer.isLoopback(req.peer) {
            guard let d = req.device else {
                guard config.devices.isEmpty && config.allowAnyDevice else {
                    return (await error(403, "permission_error", "This gateway needs a device key: update minigw and run minigw connect again",
                                        rid: rid, writer: writer), nil, nil)
                }
                return await routeAllowed(req, rid: rid, writer: writer)
            }
            guard config.deviceAllowed(d.id) else {
                Self.deviceLog.addPending(id: d.id, name: d.name, address: req.peer, client: Noise.cleanName(req.header("x-minigw-client") ?? ""))
                Self.log.info("\(rid, privacy: .public) refused unknown device \(d.name, privacy: .public) \(d.id, privacy: .public)")
                return (await error(403, "permission_error", Self.refusal(d), rid: rid, writer: writer), nil, nil)
            }
            history.seen(d.id, address: req.peer, client: Noise.cleanName(req.header("x-minigw-client") ?? ""))
        } else if let d = req.device, config.devices.contains(where: { $0.id == d.id }) {  // dovoljena naprava tudi prek loopbacka
            history.seen(d.id, address: req.peer, client: Noise.cleanName(req.header("x-minigw-client") ?? ""))
        }
        return await routeAllowed(req, rid: rid, writer: writer)
    }

    /// Native: v repozitoriju git (privzeto) agenti delajo vsak na svoji veji v klonu → (koren, podmapa); nil = v mapi sami
    /// (ni git, .git je datoteka, koren zunaj dovoljenih map, ali odjemalec želi native-direct), z zaklepom pisanja.
    /// ponytail: odločitev le tu; pozneje nastavitev prehoda za projekt.
    static func nativeBranches(_ dir: URL, inPlace: Bool, roots: [String], scratch: URL) -> (top: URL, sub: String)? {
        guard !inPlace else { return nil }
        var d = dir
        while true {
            var isDir: ObjCBool = false
            let g = d.appendingPathComponent(".git")
            if FileManager.default.fileExists(atPath: g.path, isDirectory: &isDir) {
                guard isDir.boolValue, Sync.real(g)?.path == d.path + "/.git",
                      ClaudeCLI.resolveCwd(d.path, roots: roots, scratch: scratch) != nil else { return nil }
                return (d, String(dir.path.dropFirst(d.path.count)).trimmingCharacters(in: CharacterSet(charactersIn: "/")))
            }
            let up = d.deletingLastPathComponent()
            guard up.path != d.path else { return nil }
            d = up
        }
    }

    /// Ena besedilo zavrnitve v Go in Swift.
    static func refusal(_ d: Noise.Device) -> String {
        "Device \(Noise.quoted(d.name)) is not allowed on this gateway: allow it in Settings → Devices (compare the ID \(d.id)), or run minigw gw devices allow \(d.id)"
    }

    private func routeAllowed(_ req: HTTPRequest, rid: String, writer: ResponseWriter) async -> (Int, String?, String?) {
        if ScratchOwner.blocked.withLock({ $0 }) {  // N4: Scratch je mapa drugega prehoda
            let st = ScratchOwner.state(config.scratchURL, id: config.instanceID)
            return (await error(503, "api_error", "Gateway: " + ScratchOwner.message(config.scratchURL, st.isEmpty ? ScratchOwner.stale : st),
                                rid: rid, writer: writer), nil, nil)
        }

        switch (req.method, req.path) {
        case ("GET", "/minigw/v1/running"):  // the asking device's own running requests (minigw running); nothing of other devices
            return (await json(200, running.reply(owner: RunningRegistry.owner(req)), rid: rid, writer: writer), nil, nil)

        case ("GET", "/v1/models"):
            return (await json(200, await modelList(siri: config.siriAllowed(peer: req.peer, device: req.device)), rid: rid, writer: writer), nil, nil)

        case ("POST", "/v1/messages"), ("POST", "/v1/messages/count_tokens"):
            guard let body = try? JSONSerialization.jsonObject(with: req.body) as? [String: Any],
                  let model = body["model"] as? String else {
                return (await error(400, "invalid_request_error", "Body must be JSON with a model field", rid: rid, writer: writer), nil, nil)
            }
            guard let r = await catalog.route(model) else {
                // ponovitev brez pretoka po omejitvi agenta, sporočeni v toku (AgentError.note): isti 429 brez novega zagona CLI
                if req.path == "/v1/messages", body["stream"] as? Bool != true, let hit = AgentError.recent(AgentError.key(req, model: model, body: body)) {
                    return (await error(hit.status, Router.errorType(hit.status), hit.message, rid: rid, extra: [("x-should-retry", "false")], writer: writer), model, nil)
                }
                if config.siri.enabled, Siri.ids.contains(model) {
                    guard config.siriAllowed(peer: req.peer, device: req.device) else {
                        let who = req.device.map { "device “\($0.name)”" } ?? "this client (update minigw to 0.4.4 or newer)"
                        return (await error(400, "invalid_request_error",  // 403 Claude Code prikaže kot napako prijave
                                            "Siri AI is not allowed for \(who): allow it in Mini Gateway → Settings → Siri AI → Devices",
                                            rid: rid, writer: writer), model, "siri-ai")
                    }
                    if req.path.hasSuffix("/count_tokens") {
                        return (await json(200, ["input_tokens": req.body.count / 4], rid: rid, writer: writer), model, "siri-ai")
                    }
                    return (await runSiri(req, body: body, rid: rid, writer: writer), model, "siri-ai")
                }
                if Grok.isGrok(model) { return (await refuseGrok(rid: rid, writer: writer), model, "grok") }
                if config.codex.enabled, let codexModel = Codex.match(model), codexModel.map(config.codex.isModelEnabled) ?? true {
                    if req.path.hasSuffix("/count_tokens") {
                        return (await json(200, ["input_tokens": req.body.count / 4], rid: rid, writer: writer), model, "codex")
                    }
                    return (await syncRun(agent: "codex", req: req, rid: rid, writer: writer) { await runCodex(req, body: body, model: codexModel, rid: rid, writer: await early(req, body, rid, writer)) }, model, "codex")
                }
                if config.foundry.enabled, model.hasPrefix(Foundry.prefix), Foundry.validModel(String(model.dropFirst(Foundry.prefix.count))) {
                    if req.path.hasSuffix("/count_tokens") {
                        return (await json(200, ["input_tokens": req.body.count / 4], rid: rid, writer: writer), model, "foundry")
                    }
                    return (await runFoundry(req, body: body, model: String(model.dropFirst(Foundry.prefix.count)), rid: rid, writer: writer), model, "foundry")
                }
                if config.copilot.enabled, let copilotModel = Copilot.match(model) {
                    if req.path.hasSuffix("/count_tokens") {
                        return (await json(200, ["input_tokens": req.body.count / 4], rid: rid, writer: writer), model, "copilot")
                    }
                    return (await syncRun(agent: "copilot", req: req, rid: rid, writer: writer) { await runCopilot(req, body: body, model: copilotModel, rid: rid, writer: await early(req, body, rid, writer)) }, model, "copilot")
                }
                if config.appleFM.enabled, AppleFM.ids.contains(model) {
                    if req.path.hasSuffix("/count_tokens") {
                        return (await json(200, ["input_tokens": req.body.count / 4], rid: rid, writer: writer), model, "apple-fm")
                    }
                    return (await runFM(req, body: body, rid: rid, writer: writer), model, "apple-fm")
                }
                if config.claudeCLI.enabled, let m = ClaudeCLI.match(model) {
                    if req.path.hasSuffix("/count_tokens") {
                        return (await json(200, ["input_tokens": req.body.count / 4], rid: rid, writer: writer), model, "claude-cli")
                    }
                    return (await syncRun(agent: "claude", req: req, rid: rid, writer: writer) { await runCLI(req, body: body, cliModel: m.cliModel, chatOnly: m.chatOnly, rid: rid, writer: await early(req, body, rid, writer)) },
                            model, "claude-cli")
                }
                return (await error(404, "not_found_error", "Unknown model: \(model)", rid: rid, writer: writer), model, nil)
            }
            // Claude Code za neznan ID »claude-…« privzame 200K; pravo okno uveljavi router.
            // Ta napaka v Claude Code sproži reaktivno kompakcijo.
            if let window = r.window, req.path == "/v1/messages", req.body.count / 4 > window {
                // ponytail: ocena bajti/4; upstream count_tokens, če bo ocena premalo natančna
                return (await error(400, "invalid_request_error", "prompt is too long: \(req.body.count / 4) tokens > \(window) maximum",
                                    rid: rid, writer: writer), model, r.provider.id)
            }
            // The level the client's Claude Code runs with: above the owner's cap for the model = refused, the upstream is not called.
            if let level = req.header("x-claude-mini-tools"), !level.isEmpty,
               let msg = Profiles.toolsLevelRefusal(level: level, cap: r.provider.toolsCap(r.name), provider: r.provider.name, model: r.name) {
                return (await error(400, "invalid_request_error", msg, rid: rid, writer: writer), model, r.provider.id)
            }
            guard let key = secrets.get(r.provider.id), !key.isEmpty else {
                return (await error(503, "api_error", "No API key configured for \(r.provider.name)", rid: rid, writer: writer), model, r.provider.id)
            }
            let status = await passthrough(req, body: body, route: r, key: key, rid: rid, writer: writer)
            return (status, model, r.provider.id)

        // minigw: mapa odjemalca za claude -p (glej ShareHub).
        case ("POST", "/minigw/share"):
            guard let session = req.header("x-claude-mini-session"), !session.isEmpty,
                  let cwd = req.header("x-claude-mini-cwd"), !cwd.isEmpty else {
                return (await error(400, "invalid_request_error", "Missing session or cwd", rid: rid, writer: writer), nil, nil)
            }
            // --minigw-work=sync: kopija v scratch/sync/<naprava>/<mapa>, ohranjena med sejami; druga naprava ali mapa je ne doseže.
            // Oddaljen odjemalec brez dokaza naprave bi si delil kopijo z drugimi → sync zavrnjen.
            let sync = req.header("x-claude-mini-work") == "sync"
            let owner = Self.nativeOwner(req)
            // --minigw-work=native: mapa iz izziva (POST /minigw/native), ki ga je odjemalec rešil skozi svoj priklop.
            var native: URL?
            if req.header("x-claude-mini-work") == "native" {
                guard req.header("x-share-mode") != "ro" else {  // brez priklopa rdonly ni mogoče zagotoviti
                    return (await error(400, "invalid_request_error", "Native mode cannot be read-only", rid: rid, writer: writer), nil, "share")
                }
                guard let owner, let dir = await Self.natives.verify(id: req.header("x-native-id") ?? "", proof: req.header("x-native-proof") ?? "", owner: owner) else {
                    return (await error(403, "permission_error", "Native mode: the folder check failed", rid: rid, writer: writer), nil, "share")
                }
                native = dir
            }
            // --minigw-work=worktree: golo zrcalo v scratch/repos/<naprava>/<repozitorij>.git, kloni v scratch/worktrees (Worktree).
            let worktree = req.header("x-claude-mini-work") == "worktree"
            if sync || worktree, owner == nil {
                return (await error(400, "invalid_request_error", "Sync needs an encrypted connection with a device key (run minigw connect again)",
                                    rid: rid, writer: writer), nil, "share")
            }
            let readOnly = req.header("x-share-mode") == "ro"
            var tree: ShareHub.Tree?
            // native z git (privzeto): agenti na svojih vejah v klonih, repozitorij uporabnika le dobi veje (Worktree.localSnapshot)
            if let dir = native, let owner, let (top, sub) = Self.nativeBranches(dir, inPlace: req.header("x-native-inplace") == "1",
                                                                              roots: checkedRoots, scratch: config.scratchURL) {
                guard Worktree.scratchIsSafe(config.scratchURL) else {
                    return (await error(400, "invalid_request_error", "Native mode on a git repository: the Scratch folder must not be in a temporary or build cache folder (or use native-direct)",
                                        rid: rid, writer: writer), nil, "share")
                }
                let id = Sync.folderID(top.path)
                tree = ShareHub.Tree(repo: config.scratch("repos").appendingPathComponent(owner).appendingPathComponent(id + ".git"),
                                     worktrees: config.scratch("worktrees").appendingPathComponent(owner).appendingPathComponent(id), sub: sub, local: top)
                native = nil
            }
            if worktree {
                guard Worktree.scratchIsSafe(config.scratchURL) else {
                    return (await error(400, "invalid_request_error", "Worktree mode: the Scratch folder must not be in a temporary or build cache folder",
                                        rid: rid, writer: writer), nil, "share")
                }
                guard !readOnly, let (top, sub) = Worktree.clientTree(top: req.header("x-worktree-top") ?? "", cwd: cwd) else {
                    return (await error(400, "invalid_request_error", "Worktree mode needs a writable git repository that contains the folder",
                                        rid: rid, writer: writer), nil, "share")
                }
                guard sub.isEmpty || !sub.split(separator: "/", omittingEmptySubsequences: false)
                    .contains(where: { $0.isEmpty || $0 == "." || $0 == ".." || $0.contains("\0") || Sync.isGitPath(String($0)) }) else {
                    return (await error(400, "invalid_request_error", "Bad folder path", rid: rid, writer: writer), nil, "share")
                }
                let id = Sync.folderID(top)
                tree = ShareHub.Tree(repo: config.scratch("repos").appendingPathComponent(owner!).appendingPathComponent(id + ".git"),
                                     worktrees: config.scratch("worktrees").appendingPathComponent(owner!).appendingPathComponent(id), sub: sub)
            }
            let copy = sync ? config.scratch("sync").appendingPathComponent(owner!)  // samo za branje: ločena kopija
                .appendingPathComponent(Sync.folderID(cwd) + (readOnly ? "-ro" : "")) : nil
            if let copy, Sync.tooManyCopies(copy) {
                return (await error(429, "rate_limit_error", "This device already has \(Sync.maxCopies) synced folders on the gateway; unused ones expire after 14 days; the owner can remove one with `minigw gw sync remove`",
                                    rid: rid, writer: writer), nil, "share")
            }
            guard let key = await Self.shares.register(session: session, cwd: cwd, key: req.header("x-share-key"),
                                                       readOnly: readOnly, copy: copy, device: req.device?.id, native: native, tree: tree,
                                                       gitWrites: req.header("x-git-writes") == "1") else {
                return (await error(409, "invalid_request_error", "Session already has a folder", rid: rid, writer: writer), nil, "share")
            }
            // starejši odjemalci: le key; branches = veje v repozitoriju, lock = en pisoči agent naenkrat (native v mapi sami)
            var reply: [String: Any] = tree?.local != nil ? ["key": key, "branches": true] : native != nil ? ["key": key, "lock": true] : ["key": key]
            if !readOnly, case let c = cappedKinds(await Self.shares.sessionMode(session, device: req.device?.id).mode), !c.isEmpty {
                reply["capped"] = c  // #60
            }
            return (await json(200, reply, rid: rid, writer: writer), nil, "share")
        case ("GET", "/minigw/share/next"):
            switch await Self.shares.poll(key: req.header("x-share-key") ?? "") {
            case .none:
                return (await error(404, "not_found_error", "No such share", rid: rid, writer: writer), nil, "share")
            case .some(.none):
                try? await writer.write(HTTPResponse.head(status: 204, headers: [], contentLength: 0))
                return (204, nil, "share")
            case .some(.some(let job)):
                let body = (try? JSONEncoder().encode(job)) ?? Data()
                try? await writer.write(HTTPResponse.head(status: 200, headers: [("Content-Type", "application/json")], contentLength: body.count) + body)
                return (200, nil, "share")
            }
        case ("POST", "/minigw/share/reply"):
            guard let r = try? JSONDecoder().decode(DAVReply.self, from: req.body) else {
                return (await error(400, "invalid_request_error", "Bad reply", rid: rid, writer: writer), nil, "share")
            }
            let ok = await Self.shares.reply(key: req.header("x-share-key") ?? "", r)
            try? await writer.write(HTTPResponse.head(status: ok ? 204 : 404, headers: [], contentLength: 0))
            return (ok ? 204 : 404, nil, "share")
        // minigw --minigw-work=sync (glej Sync): manifest, datoteke k routerju, spremembe agenta nazaj.
        case ("POST", "/minigw/sync/manifest"):
            guard let files = try? JSONDecoder().decode([Sync.Entry].self, from: req.body) else {
                return (await error(400, "invalid_request_error", "Bad manifest", rid: rid, writer: writer), nil, "share")
            }
            if let why = Sync.overQuota(files) {  // #1, #9: odjemalec ne napolni diska routerja
                return (await error(413, "invalid_request_error", why, rid: rid, writer: writer), nil, "share")
            }
            await Self.shares.expireCopies(config.scratch("sync"))  // #1, #9: največ enkrat na dan
            guard let r = await Self.shares.syncManifest(key: req.header("x-share-key") ?? "", files,
                                                         execKnown: req.header("x-sync-exec") != "none", device: req.device?.id) else {  // Windows
                return (await error(404, "not_found_error", "No such share", rid: rid, writer: writer), nil, "share")
            }
            return (await json(200, ["need": r.need, "kept": r.kept], rid: rid, writer: writer), nil, "share")
        case ("POST", "/minigw/sync/ack"):
            guard let paths = try? JSONDecoder().decode([String].self, from: req.body),
                  await Self.shares.syncAck(key: req.header("x-share-key") ?? "", paths, device: req.device?.id) else {
                return (await error(404, "not_found_error", "No such share", rid: rid, writer: writer), nil, "share")
            }
            try? await writer.write(HTTPResponse.head(status: 204, headers: [], contentLength: 0))
            return (204, nil, "share")
        case ("PUT", "/minigw/sync/file"):
            let st = await Self.shares.syncPut(key: req.header("x-share-key") ?? "",
                                               path: req.header("x-sync-path")?.removingPercentEncoding ?? "", data: req.body, device: req.device?.id)
            try? await writer.write(HTTPResponse.head(status: st, headers: [], contentLength: 0))
            return (st, nil, "share")
        case ("GET", "/minigw/sync/changes"):
            guard let ch = await Self.shares.syncChanges(key: req.header("x-share-key") ?? "", device: req.device?.id), let body = try? JSONEncoder().encode(ch) else {
                return (await error(404, "not_found_error", "No such share", rid: rid, writer: writer), nil, "share")
            }
            try? await writer.write(HTTPResponse.head(status: 200, headers: [("Content-Type", "application/json")], contentLength: body.count) + body)
            return (200, nil, "share")
        case ("GET", "/minigw/sync/file"):
            guard let body = await Self.shares.syncGet(key: req.header("x-share-key") ?? "",
                                                       path: req.header("x-sync-path")?.removingPercentEncoding ?? "", device: req.device?.id) else {
                return (await error(404, "not_found_error", "No such file", rid: rid, writer: writer), nil, "share")
            }
            try? await writer.write(HTTPResponse.head(status: 200, headers: [("Content-Type", "application/octet-stream")], contentLength: body.count) + body)
            return (200, nil, "share")
        // minigw --minigw-work=worktree: bundle stanja k routerju (po delih), bundle veje agenta nazaj.
        case ("PUT", "/minigw/worktree/bundle"):
            let st = await Self.shares.worktreePut(key: req.header("x-share-key") ?? "", part: Int(req.header("x-part") ?? "") ?? -1,
                                                   nested: Worktree.parseNested(req.header("x-nested")), data: req.body, device: req.device?.id)
            try? await writer.write(HTTPResponse.head(status: st, headers: [], contentLength: 0))
            return (st, nil, "share")
        case ("GET", "/minigw/worktree/result"):
            guard let body = await Self.shares.worktreeResult(key: req.header("x-share-key") ?? "", device: req.device?.id,
                                                              nested: Worktree.parseNested(req.header("x-nested"))) else {
                return (await error(404, "not_found_error", "No result", rid: rid, writer: writer), nil, "share")
            }
            try? await writer.write(HTTPResponse.head(status: 200, headers: [("Content-Type", "application/octet-stream")], contentLength: body.count) + body)
            return (200, nil, "share")
        case ("POST", "/minigw/native"):
            return (await nativeChallenge(req, rid: rid, writer: writer), nil, "share")
        case ("DELETE", "/minigw/native"):
            let st = await nativeDiscard(req)
            try? await writer.write(HTTPResponse.head(status: st, headers: [], contentLength: 0))
            return (st, nil, "share")
        case ("POST", "/minigw/run"):
            return (await runCommand(req, rid: rid, writer: writer), nil, "run")
        case ("DELETE", "/minigw/share"):
            await Self.shares.unregister(key: req.header("x-share-key") ?? "")
            try? await writer.write(HTTPResponse.head(status: 204, headers: [], contentLength: 0))
            return (204, nil, "share")

        default:
            return (await error(404, "not_found_error", "Not found: \(req.method) \(req.path)", rid: rid, writer: writer), nil, nil)
        }
    }

    /// sync: izvajanje agenta v svojem klonu kopije (ShareHub.run); zaklep kopije velja le za prenos, prevzem in združitev,
    /// zato agenti v isti mapi delajo vzporedno. Klon se odstrani tudi ob napaki ali prekinitvi.
    /// #4: agent v sinhronizirani mapi s pretokom: glava 200 in komentarji SSE takoj, prenos mape lahko traja minute
    /// (Claude Code bi po 10 minutah brez bajtov poskusil znova). Drugače isti writer.
    func early(_ req: HTTPRequest, _ body: [String: Any], _ rid: String, _ writer: ResponseWriter) async -> ResponseWriter {
        guard body["stream"] as? Bool == true, (body["tools"] as? [Any])?.isEmpty == false,
              let sid = req.header("x-claude-mini-session") else { return writer }
        let sync = await Self.shares.isSync(session: sid), inPlace = await Self.shares.inPlace(session: sid)
        guard sync || inPlace else { return writer }  // sync: prenos; v mapi sami: čakanje na zaklep pisanja
        let w = EarlyStreamWriter(writer)
        await w.begin(rid: rid)
        return w
    }

    /// Vgnezdena zahteva (AgentRun): pravila verige, nato v izvajanju klicatelja (ista mapa, isti klon; konča ga klicatelj).
    func syncRun(agent: String, req: HTTPRequest, rid: String, writer: ResponseWriter, _ run: () async -> Int) async -> Int {
        if let core, let why = RouterConfig.coreLinkProblem(store: core.store) {  // 0.6.0 (#106): every agent run, any kind
            return await error(403, "permission_error", "\(Self.agentNames[agent] ?? agent) cannot run: \(why)", rid: rid, writer: writer)
        }
        if let p = AgentRun.current {
            if let why = AgentRun.refusal(agent) { return await error(403, "permission_error", why, rid: rid, writer: writer) }
            Self.reqState?.project = p.project  // 0.6.0: a nested run inherits the root's project; the header is never read from it
            let status = await ShareHub.$run.withValue(p.runID) { await ShareHub.$agent.withValue(agent) { await run() } }
            if let id = p.runID { Self.runBranch?.branch = await Self.shares.runBranch(id) }  // veja klicatelja
            return status
        }
        switch await admitProject(req) {  // 0.6.0 (D7): the project header of an agent request; a refused request never runs, and never without its project
        case .none: break
        case .admitted(let p): Self.reqState?.project = p
        case .refused(let status, let type, let message, let retryAfter):
            return await refuseProject(status, type, message, retryAfter: retryAfter, rid: rid, writer: writer)
        }
        let id = UUID().uuidString
        let status = await ShareHub.$run.withValue(id) { await ShareHub.$agent.withValue(agent) { await run() } }
        Self.runBranch?.branch = await Self.shares.runBranch(id)  // pred finish: mesto izvajanja se tam sprosti
        await Self.shares.finish(run: id)
        return status
    }

    /// Dejstva izvajanja zahteve (handle → syncRun, agent → recordSession): veja (vgnezdeni klic dobi vejo klicatelja);
    /// #46a: omejitve, ki jih je izvajanje res uporabilo (readOnly nil = brez izvajanja agenta, cap: omejitev #45).
    final class RunBranch: @unchecked Sendable {
        var branch: String?
        var readOnly: Bool?
        var cap = ""
    }
    @TaskLocal static var runBranch: RunBranch?

    /// #45: zaupanje omejitve agenta (work) in načina seje; višje = manj zaupanja. chat nima mape (brez omejitve).
    static let workLevels = ["": 0, "direct": 0, "sync": 1, "worktree": 2]
    static let modeLevels = ["direct": 0, "native-direct": 0, "sync": 1, "native": 2, "worktree": 2]
    static let agentNames = ["claude": "Claude CLI", "codex": "Codex", "copilot": "Copilot"]

    /// Omejitev načina agenta `kind` (claude, codex, grok, copilot); "" = direct.
    func workCap(_ kind: String) -> String {
        switch kind {
        case "claude": config.claudeCLI.work
        case "codex": config.codex.work
        case "copilot": config.copilot.work
        default: ""
        }
    }

    /// #60: agenti, ki v načinu seje `mode` zaradi omejitve (work) le berejo; odgovor na registracijo mape jih pove
    /// odjemalcu za začetno vrstico (starejši odjemalci polje prezrejo).
    func cappedKinds(_ mode: String) -> [String] {
        guard let level = Self.modeLevels[mode] else { return [] }
        return Self.agentNames.keys.sorted().filter { level < Self.workLevels[workCap($0)] ?? 0 }
    }

    /// #45: način seje (iz deljenja na prehodu, ne iz glave) je nad omejitvijo agenta → vrne omejitev in pošlje opombo
    /// odjemalcu; agent tedaj le bere. Vgnezdeni klic: seja klicatelja, omejitev vprašanega agenta. nil = brez omejitve.
    func capped(_ req: HTTPRequest, kind: String) async -> String? {
        let cap = workCap(kind), session = req.header("x-claude-mini-session") ?? ""
        guard let level = Self.modeLevels[await Self.shares.sessionMode(session, device: req.device?.id).mode],
              level < Self.workLevels[cap] ?? 0 else { return nil }
        let modes = cap == "sync" ? "sync or worktree mode" : "worktree mode"
        let msg = "Mini Gateway lets \(Self.agentNames[kind] ?? kind) change files only in \(modes), so it only read the folder (\(cap == "worktree" ? "in a git repository, " : "")run minigw --minigw-work=\(cap))"
        Self.runBranch?.cap = cap
        if await Self.shares.firstCapNote(session: session, kind: kind) {  // L4: enkrat na sejo in agenta
            Task { await Self.shares.note(session: session, msg) }  // ne čaka na odgovor minigw
        }
        return cap
    }

    /// Proces odjemalca na loopbacku je tega uporabnika in ni agent (PeerProcess.sameUserApp); testi ga zamenjajo.
    nonisolated(unsafe) static var localPeer: @Sendable (_ peerPort: UInt16, _ routerPort: UInt16) -> Bool = {
        PeerProcess.sameUserApp(peerPort: $0, routerPort: $1)
    }

    /// Zahteva za modele brez žetona od aplikacije tega uporabnika na tem Macu (kot localApp v minigw serve). Brskalnik je
    /// ne more poslati: anthropic-version ali x-api-key zahteva CORS preflight (router ne pošlje glav CORS), Host je
    /// loopback (ne DNS rebinding), brez Origin. Drugi uporabniki, drugi računalniki in agenti: žeton.
    func localApp(_ req: HTTPRequest) -> Bool {
        guard config.allowLocalApps, ["GET /v1/models", "POST /v1/messages", "POST /v1/messages/count_tokens"].contains(req.method + " " + req.path),
              RouterServer.isLoopback(req.peer), req.header("origin") == nil,
              req.header("anthropic-version") != nil || req.header("x-api-key") != nil else { return false }
        guard Self.loopbackHost(req) else { return false }
        return Self.localPeer(req.peerPort, config.port)
    }

    /// Host je loopback (127.0.0.1, [::1], localhost, z vrati ali brez), ne DNS rebinding (kot Go loopbackHost).
    static func loopbackHost(_ req: HTTPRequest) -> Bool {
        var host = req.header("host") ?? ""
        if host.hasPrefix("["), let end = host.firstIndex(of: "]") { host = String(host[host.index(after: host.startIndex)..<end]) }
        else if let colon = host.lastIndex(of: ":"), host.firstIndex(of: ":") == colon { host = String(host[..<colon]) }
        // M1: le pravi naslov IP (inet_pton), ne ime »127.evil.example« (DNS rebinding)
        var a4 = in_addr(), a6 = in6_addr()
        let ip = inet_pton(AF_INET, host, &a4) == 1 || inet_pton(AF_INET6, host, &a6) == 1
        return host == "localhost" || (ip && RouterServer.isLoopback(host))
    }

    /// Nov žeton prehoda: »mgw-« + base64url(32 naključnih bajtov), kot Go minigw serve. Predpone nihče ne preverja,
    /// zato starejši žetoni sk-siri-… ostanejo veljavni.
    public static func newToken() -> String {
        "mgw-" + Noise.base64url(SymmetricKey(size: .bits256).withUnsafeBytes { Data($0) })
    }

    func authorized(_ req: HTTPRequest) -> Bool {
        let bearer = req.header("authorization").flatMap { $0.hasPrefix("Bearer ") ? String($0.dropFirst(7)) : nil }
        guard let given = bearer ?? req.header("x-api-key"), !token.isEmpty else { return false }
        // Primerjava v konstantnem času.
        let a = Array(given.utf8), b = Array(token.utf8)
        return a.count == b.count && zip(a, b).reduce(0) { $0 | ($1.0 ^ $1.1) } == 0
    }

    func modelList(siri siriAllowed: Bool = true) async -> [String: Any] {
        let created = ISO8601DateFormatter().string(from: Date(timeIntervalSince1970: 1_767_225_600))
        var seen: Set<String> = []
        var data: [[String: Any]] = await catalog.working().compactMap { r in
            guard seen.insert(r.alias).inserted else { return nil }  // prvi ponudnik z imenom zmaga
            let window = r.window.map { " · \($0 / 1000)K" } ?? ""
            return ["type": "model", "id": r.alias, "display_name": "\(r.name) · \(r.provider.name)",
                    "description": "\(r.provider.name) · \(r.upstream)\(window)", "created_at": created,
                    "minigw_tools": r.provider.toolsCap(r.name), "minigw_provider": r.provider.name]  // the client refuses a level above it (Profiles.editRefusal)
        }
        if config.siri.enabled, siriAllowed, SiriAX.trusted(prompt: false), FileManager.default.fileExists(atPath: SiriAX.appPath) {
            data.append(["type": "model", "id": "claude-siri-ai", "display_name": "Siri AI",
                         "description": "Siri AI app · no tools · uses this Mac's personal data", "created_at": created])
        }
        if config.appleFM.enabled, case .available = SystemLanguageModel.default.availability {
            let context = await AppleFM.contextSize()
            data.append(["type": "model", "id": "claude-apple-fm", "display_name": "Apple Foundation Models",
                         "description": "On-device · \(context / 1000)K context · no tools", "created_at": created])
        }
        if config.claudeCLI.enabled, await probes.ok("claude-cli") {  // vgrajeni opus/sonnet/haiku so že v izbirniku Claude Code
            data += ClaudeCLI.families.map { m in
                ["type": "model", "id": ClaudeCLI.agentPrefix + m, "display_name": "\(m.capitalized) · Claude CLI",
                 "description": "claude -p · \(m) · tools in your folder", "created_at": created]
            }
        }
        if config.codex.enabled, let exe = await Codex.executable(config.codex.executable) {
            data.append(["type": "model", "id": "claude-codex", "display_name": "Codex · Codex CLI",
                         "description": "codex exec · default model · tools in your folder", "created_at": created])
            data += await offPool { Codex.catalog(exe) }.filter { config.codex.isModelEnabled($0.slug) }.map { m in  // runs `codex debug models` and waits: not on a pool thread (as Admin.swift)
                ["type": "model", "id": Codex.prefix + m.slug, "display_name": "\(m.name) · Codex CLI",
                 "description": "codex exec · \(m.slug)\(m.window.map { " · \($0 / 1000)K" } ?? "") · tools in your folder",
                 "created_at": created]
            }
        }
        if config.copilot.enabled, await Copilot.executable(config.copilot.executable) != nil {
            data.append(["type": "model", "id": "claude-copilot", "display_name": "Copilot · Copilot CLI",
                         "description": "copilot -p · default model (auto) · tools in your folder", "created_at": created])
            data += config.copilot.modelList.map { m in
                ["type": "model", "id": Copilot.prefix + m, "display_name": "\(m) · Copilot CLI",
                 "description": "copilot -p · \(m) · tools in your folder", "created_at": created]
            }
        }
        data += await foundryModelList(created: created)
        return ["data": data, "has_more": false,
                "first_id": data.first?["id"] ?? NSNull(), "last_id": data.last?["id"] ?? NSNull()]
    }

    /// Naprej le ?beta=true; drugih parametrov naprave ne (ključ skrbnika jih overi).
    static func betaQuery(_ q: String?) -> String {
        let items = URLComponents(string: "?" + (q ?? ""))?.queryItems ?? []
        return items.contains { $0.name == "beta" && $0.value == "true" } ? "?beta=true" : ""
    }

    /// Zamenja ime modela in overitev, telo in SSE tok prepošlje nespremenjena.
    func passthrough(_ req: HTTPRequest, body: [String: Any], route r: Route, key: String,
                     rid: String, writer: ResponseWriter) async -> Int {
        var body = body
        body["model"] = r.upstream
        ProviderBody.normalize(baseURL: r.provider.baseURL, &body)
        let reasoningApplied = ProviderBody.applyReasoning(path: req.path, header: req.header("x-claude-mini-reasoning"), &body)
        if let e = r.provider.urlError {  // http brez Allow http ali do javnega naslova: ključ ne gre nešifriran
            return await error(502, "api_error", "\(r.provider.name): \(e)", rid: rid, writer: writer)
        }
        let base = r.provider.baseURL.hasSuffix("/") ? String(r.provider.baseURL.dropLast()) : r.provider.baseURL
        guard let url = URL(string: base + req.path + (Self.betaQuery(req.query))),
              let data = try? JSONSerialization.data(withJSONObject: body) else {
            return await error(500, "api_error", "Bad upstream URL for \(r.provider.name)", rid: rid, writer: writer)
        }
        var up = URLRequest(url: url)
        up.httpMethod = "POST"
        up.httpBody = data
        up.setValue("application/json", forHTTPHeaderField: "content-type")
        up.setValue("Bearer \(key)", forHTTPHeaderField: "authorization")
        for h in ["anthropic-version", "anthropic-beta"] {
            if let v = req.header(h) { up.setValue(v, forHTTPHeaderField: h) }
        }

        var headSent = false
        var writing = false  // a write to the client is under way (if it throws, the client went away)
        var status = 502
        if reasoningApplied { Self.reqState?.reasoning = "off" }
        dispatched(r.provider.id, upstreamModel: r.upstream, price: r.price)  // the upstream request goes out (usage event)
        do {
            let (bytes, resp) = try await Self.session(session, for: url).bytes(for: up)
            guard let http = resp as? HTTPURLResponse else { throw URLError(.badServerResponse) }
            status = http.statusCode
            Self.reqState?.upstreamStatus = status
            if status == 404, req.path.hasSuffix("/count_tokens") {  // #78: OpenRouter nima count_tokens → ocena kot pri agentih
                return await json(200, ["input_tokens": req.body.count / 4], rid: rid, writer: writer)
            }
            if !(200..<300).contains(status) {  // telesa upstreama ne prepošljemo surovo
                var d = Data()
                do {
                    for try await byte in bytes {
                        d.append(byte)
                        if d.count >= 64 << 10 { break }
                    }
                } catch {}
                let (st, msg) = Self.upstreamError(status: status, name: r.provider.name, baseURL: r.provider.baseURL, body: d, key: key)
                // 429 ponudnika (npr. brezplačni model na OpenRouterju) brez ponavljanja, kot omejitev agenta
                return await self.error(st, Self.errorType(st), msg, rid: rid,
                                        extra: st == 429 || status == 403 && spendingLimit(baseURL: r.provider.baseURL, body: d) ? [("x-should-retry", "false")] : [], writer: writer)
            }
            try await writer.write(HTTPResponse.head(status: status, headers: [
                ("Content-Type", http.value(forHTTPHeaderField: "content-type") ?? "application/json"),
                ("Cache-Control", "no-cache"),
                ("request-id", rid),
            ]))
            headSent = true
            var chunk = Data()
            for try await byte in bytes {
                chunk.append(byte)
                if byte == 0x0A || chunk.count >= 16 * 1024 {  // SSE dogodki gredo naprej sproti
                    writing = true
                    try await writer.write(chunk)
                    writing = false
                    chunk.removeAll(keepingCapacity: true)
                }
            }
            if !chunk.isEmpty { writing = true; try await writer.write(chunk) }
            return status
        } catch {
            if headSent {  // the client or the upstream broke the stream: only the upstream's break is a failure of this request
                if writing || Task.isCancelled { Self.reqState?.markClientGone() } else { Self.reqState?.fail((error as? URLError)?.code == .timedOut ? "timeout" : "stream") }
                return status
            }
            Self.reqState?.fail(Task.isCancelled ? "" : (error as? URLError)?.code == .timedOut ? "timeout" : "unreachable")
            return await self.error(502, "api_error", "\(r.provider.name) unreachable: \(error.localizedDescription)", rid: rid, writer: writer)
        }
    }

    /// Napaka upstreama kot napaka Anthropic (kot upstreamError v Go): le error.message, očiščeno, največ 300 bajtov.
    /// 401/403 → 502: Claude Code bi ju prikazal kot napačno prijavo v router.
    static func upstreamError(status: Int, name: String, baseURL: String = "", body: Data, key: String = "") -> (Int, String) {
        var msg = ((try? JSONSerialization.jsonObject(with: body)) as? [String: Any])
            .flatMap { $0["error"] as? [String: Any] }?["message"] as? String ?? ""
        if msg.isEmpty { msg = String(decoding: body, as: UTF8.self) }
        msg = String(String.UnicodeScalarView(msg.unicodeScalars.filter {
            $0 == "\n" || ($0.properties.generalCategory != .control && $0.properties.generalCategory != .format && $0.value != 0x2028 && $0.value != 0x2029)  // tudi bidi
        })).trimmingCharacters(in: .whitespacesAndNewlines)
        msg = redactSecrets(msg, key: key)
        msg = String(String.UnicodeScalarView(msg.unicodeScalars.prefix(300)))
        while msg.utf8.count > 300 { msg.unicodeScalars.removeLast() }
        switch status {
        case 403 where spendingLimit(baseURL: baseURL, body: body): return (502, "OpenRouter: spending limit reached")
        case 403: return (502, "\(name): access denied: \(msg)")
        case 401: return (502, "\(name): HTTP \(status), check the API key (minigw gw provider add \(name))")
        case 400...599: return (status, "\(name): \(msg)")
        default: return (502, "\(name): HTTP \(status): \(msg)")
        }
    }

    func json(_ status: Int, _ obj: Any, rid: String, extra: [(String, String)] = [], writer: ResponseWriter) async -> Int {
        let body = (try? JSONSerialization.data(withJSONObject: obj, options: [.sortedKeys, .withoutEscapingSlashes])) ?? Data("{}".utf8)
        try? await writer.write(HTTPResponse.head(status: status, headers: [
            ("Content-Type", "application/json"), ("request-id", rid),
        ] + extra, contentLength: body.count) + body)
        return status
    }

    func error(_ status: Int, _ type: String, _ message: String, rid: String, extra: [(String, String)] = [], writer: ResponseWriter) async -> Int {
        await json(status, ["type": "error", "error": ["type": type, "message": message]], rid: rid, extra: extra, writer: writer)
    }

    static func errorType(_ status: Int) -> String {
        switch status {
        case 401: "authentication_error"
        case 403: "permission_error"
        case 404: "not_found_error"
        case 413: "request_too_large"
        case 429: "rate_limit_error"
        case 400..<500: "invalid_request_error"
        default: "api_error"
        }
    }
}

/// Rezultati preverjanj ponudnikov. Uspeh se zapomni; neuspeh se ob naslednjem klicu preveri znova.
actor Probes {
    private var passed: Set<String> = []
    private var running: [String: Task<Bool, Never>] = [:]
    private var work: [String: @Sendable () async -> Bool] = [:]

    func start(_ id: String, _ check: @escaping @Sendable () async -> Bool) {
        work[id] = check
        running[id] = Task { await check() }
    }

    /// Počaka največ `wait` (discovery v Claude Code ima 3 s), sicer šteje kot »še ne«.
    func ok(_ id: String, wait: Duration = .seconds(2)) async -> Bool {
        if passed.contains(id) { return true }
        guard let task = running[id] else { return false }
        let result = await firstOf(task, within: wait)
        if result == true {
            passed.insert(id)
            return true
        }
        if result == false, let check = work[id] { running[id] = Task { await check() } }  // poskusi znova naslednjič
        return false
    }
}

/// Modeli zunanjih ponudnikov. Ob vklopu jih odkrije pri upstreamu (`/v1/models`, okno iz `context_length`
/// ali LiteLLM `/model/info`); polje Models v nastavitvah izbor le zoži in poimenuje.
/// Seznam se osveži, ko je starejši od 5 minut; neuspeh se poskusi znova ob naslednjem klicu.
actor Catalog {
    struct Entry: Sendable {
        let routes: [Route]
        let ok: Bool  // upstream je odgovoril → modeli so preverjeni
        let at: Date
    }

    private let providers: [ProviderConfig]
    private let secrets: SecretStore
    private let session: URLSession
    private var entries: [String: Entry] = [:]
    private var loading: [String: Task<Entry, Never>] = [:]
    static let maxAge: TimeInterval = 300

    init(providers: [ProviderConfig], secrets: SecretStore, session: URLSession) {
        self.providers = providers
        self.secrets = secrets
        self.session = session
    }

    func refreshAll() { for p in providers { _ = load(p) } }

    /// Najprej ponudnik v vrstnem redu nastavitev; ime ali objavljeni ID.
    func route(_ model: String) async -> Route? {
        for p in providers {
            loadIfStale(p)
            // First load (no list yet, no manual aliases): wait up to 2 s as before; a stale list never waits, prices refresh in the background.
            if entries[p.id] == nil, p.aliasPairs.isEmpty, let t = loading[p.id] { _ = await firstOf(t, within: .seconds(2)) }
            let routes = entries[p.id]?.routes ?? p.aliasPairs.map {
                Route(provider: p, name: $0.alias, alias: ProviderConfig.publishedID($0.alias), upstream: $0.upstream, window: $0.window)
            }
            if let r = routes.first(where: { $0.name == model || $0.alias == model }) { return r }
        }
        return nil
    }

    func working() async -> [Route] {
        var out: [Route] = []
        for p in providers { if let e = await entry(p), e.ok { out += e.routes.sorted { $0.alias < $1.alias } } }
        return out
    }

    func status() async -> [String: Bool] {
        var out: [String: Bool] = [:]
        for p in providers { out[p.id] = await entry(p)?.ok ?? false }
        return out
    }

    /// ready (the list is loaded), loading (a load is still running) or failed (the last load failed; the log says why): the status shows
    /// "still loading" and "failed" differently (as the Go gateway).
    func states() async -> [String: String] {
        var out: [String: String] = [:]
        for p in providers {
            if await entry(p)?.ok == true { out[p.id] = "ready" } else { out[p.id] = loading[p.id] != nil ? "loading" : "failed" }
        }
        return out
    }

    /// Čaka največ 2 s (discovery v Claude Code ima 3 s); medtem velja zadnji znani seznam.
    private func entry(_ p: ProviderConfig) async -> Entry? {
        if let e = entries[p.id], e.ok, Date().timeIntervalSince(e.at) < Self.maxAge { return e }
        let task = load(p)
        if let e = entries[p.id] { return e }
        _ = await firstOf(task, within: .seconds(2))

        return entries[p.id]
    }

    private func loadIfStale(_ p: ProviderConfig) {
        if let e = entries[p.id], Date().timeIntervalSince(e.at) < Self.maxAge { return }
        _ = load(p)
    }

    private func load(_ p: ProviderConfig) -> Task<Entry, Never> {
        if let t = loading[p.id] { return t }
        let (key, session) = (secrets.get(p.id) ?? "", self.session)
        let t = Task {
            let fetch = Task { await Self.discover(p, key: key, session: session) }
            let fresh = await firstOf(fetch, within: .seconds(30)) ?? Entry(routes: [], ok: false, at: Date())
            fetch.cancel()
            finishLoad(p, fresh)
            return fresh
        }
        loading[p.id] = t
        return t
    }

    private func finishLoad(_ p: ProviderConfig, _ fresh: Entry) {
        loading[p.id] = nil
        if fresh.ok || entries[p.id] == nil {
            let routes = fresh.routes.map { route in
                var r = route
                if r.price == nil && r.priceRefreshFailed { r.price = entries[p.id]?.routes.first(where: { $0.upstream == r.upstream })?.price }
                return r
            }
            entries[p.id] = Entry(routes: routes, ok: fresh.ok, at: fresh.at)
        }
    }

    static func discover(_ p: ProviderConfig, key: String, session: URLSession) async -> Entry {
        let result = await Discovery.load(p, key: key, session: session)
        if case .failure(let f) = result { Router.log.error("discovery \(p.id, privacy: .public): \(f.message, privacy: .public)") }
        let found = try? result.get()
        let windows = Dictionary((found ?? []).map { ($0.id, $0.window) }, uniquingKeysWith: { a, _ in a }).compactMapValues { $0 }
        let prices = Dictionary((found ?? []).compactMap { m in m.price.map { (m.id, $0) } }, uniquingKeysWith: { a, _ in a })
        let failedPrices = Set((found ?? []).filter(\.priceRefreshFailed).map(\.id))
        let manual = p.aliasPairs
        let routes: [Route] = manual.isEmpty
            ? (found ?? []).filter { p.isModelEnabled($0.id) }
                .map { Route(provider: p, name: $0.id, alias: ProviderConfig.publishedID($0.id), upstream: $0.id, window: $0.window, price: $0.price, priceRefreshFailed: $0.priceRefreshFailed) }
            : manual.map { Route(provider: p, name: $0.alias, alias: ProviderConfig.publishedID($0.alias),
                                 upstream: $0.upstream, window: $0.window ?? windows[$0.upstream], price: prices[$0.upstream], priceRefreshFailed: failedPrices.contains($0.upstream)) }
        return Entry(routes: routes, ok: found != nil, at: Date())
    }
}

/// Modeli, ki jih ponudnik ponuja (za usmerjanje in za tabelo v nastavitvah).
public enum Discovery {
    public struct Model: Identifiable, Sendable, Equatable {
        public let id: String
        public let window: Int?
        var price: PriceSnapshot? = nil
        var priceRefreshFailed = false
    }

    public struct Failure: Error, Sendable {
        public let message: String
    }

    /// `nil`, če upstream ne odgovori ali ključ ne velja.
    public static func models(_ p: ProviderConfig, key: String, session: URLSession = Router.defaultSession) async -> [Model]? {
        try? await load(p, key: key, session: session).get()
    }

    /// Modeli ali razlog, zakaj jih ni (za nastavitve in dnevnik).
    public static func load(_ p: ProviderConfig, key: String, session: URLSession = Router.defaultSession) async -> Result<[Model], Failure> {
        if let e = p.urlError { return .failure(Failure(message: e)) }
        guard !key.isEmpty else { return .failure(Failure(message: String(localized: "No API key"))) }
        let list: [String: Any]
        do { list = try await fetch(p, "/v1/models", key: key, session: session) } catch { return .failure(error) }
        guard let items = list["data"] as? [[String: Any]] else {
            return .failure(Failure(message: String(localized: "Unexpected response from /v1/models")))
        }
        func window(_ item: [String: Any]) -> Int? { (item["context_length"] ?? item["max_input_tokens"] ?? item["context_window"]) as? Int }
        var windows: [String: Int] = [:]
        var prices: [String: PriceSnapshot] = [:]
        let needsInfo = p.id.lowercased() == "litellm" || items.contains(where: { window($0) == nil })
        let infoRows = needsInfo ? (try? await fetch(p, "/model/info", key: key, session: session))?["data"] as? [[String: Any]] : nil
        if let info = infoRows {
            let rates = deploymentPrices(info)
            for m in info {
                if let name = m["model_name"] as? String, let rate = rates[name] { prices[name] = PriceSnapshot(provider: p.id, model: name, source: "/model/info", rates: rate) }
                if let name = m["model_name"] as? String,
                   let w = (m["model_info"] as? [String: Any])?["max_input_tokens"] as? Int { windows[name] = w }
            }
        }
        return .success(items.compactMap { item -> Model? in
            guard let id = item["id"] as? String, !id.contains("*") else { return nil }  // LiteLLM wildcard ni model
            let price = prices[id] ?? (item["pricing"] as? [String: Any]).flatMap { PriceRates.parse($0, openRouter: true) }.map { PriceSnapshot(provider: p.id, model: id, source: "/v1/models", rates: $0) }
            return Model(id: id, window: window(item) ?? windows[id], price: price, priceRefreshFailed: p.id.lowercased() == "litellm" && infoRows == nil)
        })
    }

    static func fetch(_ p: ProviderConfig, _ path: String, key: String, session: URLSession) async throws(Failure) -> [String: Any] {
        let base = p.baseURL.hasSuffix("/") ? String(p.baseURL.dropLast()) : p.baseURL
        guard let url = URL(string: base + path), url.host != nil else { throw Failure(message: String(localized: "Invalid base URL")) }
        var r = URLRequest(url: url, timeoutInterval: 5)
        if !key.isEmpty { r.setValue("Bearer \(key)", forHTTPHeaderField: "authorization") }
        let data: Data, resp: URLResponse
        do {
            (data, resp) = try await Router.session(session, for: url).data(for: r)
        } catch {
            throw Failure(message: isLocal(url.host ?? "")
                ? String(localized: "Cannot connect (\(error.localizedDescription)). Check that this Mac can reach the server (VPN, firewall). For a device on the same subnet, also allow Mini Gateway in System Settings → Privacy & Security → Local Network.")
                : String(localized: "Cannot connect (\(error.localizedDescription))"))
        }
        let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard status == 200 else {
            throw Failure(message: [401, 403].contains(status)
                ? String(localized: "HTTP \(String(status)) – check the API key")
                : String(localized: "HTTP \(String(status)) from \(path)"))
        }
        guard let obj = priceJSON(data) else {
            throw Failure(message: String(localized: "Unexpected response from \(path)"))
        }
        return obj
    }

    /// Zasebni IPv4 ali .local: za te naslove macOS zahteva dovoljenje Local Network.
    static func isLocal(_ host: String) -> Bool {
        if host.hasSuffix(".local") || host == "localhost" { return true }
        let o = host.split(separator: ".").compactMap { Int($0) }
        guard o.count == 4 else { return false }
        return o[0] == 10 || o[0] == 127 || (o[0] == 192 && o[1] == 168) || (o[0] == 172 && (16...31).contains(o[1])) || (o[0] == 169 && o[1] == 254)
    }
}

/// Blokirajoče delo (procesi, git, drevesa datotek) na svoji niti. Ne Task.detached: ta teče v skupnem bazenu Swift
/// concurrency (ena nit na jedro); blokirane niti ga izčrpajo in zahteve routerja ter časovniki (firstOf) čakajo.
func offPool<T: Sendable>(_ work: @escaping @Sendable () -> T) async -> T {
    await withCheckedContinuation { c in Thread { c.resume(returning: work()) }.start() }
}

/// offPool za delo, ki lahko vrže napako (agenti: proces teče vso sejo).
func offPool<T: Sendable>(_ work: @escaping @Sendable () throws -> T) async throws -> T {
    try await withCheckedThrowingContinuation { c in Thread { c.resume(with: Result { try work() }) }.start() }
}

/// Rezultat opravila ali `nil` po `within`; ne čaka na opravilo, ki teče dlje (withTaskGroup bi čakal).
func firstOf<T: Sendable>(_ task: Task<T, Never>, within: Duration) async -> T? {
    let once = Once()
    return await withCheckedContinuation { (c: CheckedContinuation<T?, Never>) in
        Task { let v = await task.value; if once.claim() { c.resume(returning: v) } }
        Task { try? await Task.sleep(for: within); if once.claim() { c.resume(returning: nil) } }
    }
}

final class Once: @unchecked Sendable {
    private let lock = NSLock()
    private var done = false
    func claim() -> Bool { lock.withLock { defer { done = true }; return !done } }
    var claimed: Bool { lock.withLock { done } }
}
