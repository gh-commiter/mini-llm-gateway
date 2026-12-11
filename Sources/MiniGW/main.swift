// minigw — zažene Claude Code prek Mini Gateway.
// Podpisan pomožni program v Mini Gateway.app (Contents/Helpers); Install v PATH naredi povezavo nanj.
import CryptoKit
import Foundation
import os
import RouterCore
import Security

// L3 (#80): manjkajoči fd 0–2 (2>&-) postane /dev/null, da ga ne dobi vtičnica ali datoteka (diagnostika v datoteko).
for fd: Int32 in 0...2 where fcntl(fd, F_GETFD) == -1 { _ = open("/dev/null", fd == 0 ? O_RDONLY : O_WRONLY) }

let service = "dev.trojar.minigateway.cli"
// Keychain brez dialogov: vnos, ki minigw ne zaupa (drug podpis), vrne errSecInteractionNotAllowed in jasno napako.
SecKeychainSetUserInteractionAllowed(false)
let out = FileHandle.standardOutput, err = FileHandle.standardError
func say(_ s: String) { try? out.write(contentsOf: Data((s + "\n").utf8)) }
/// Besedilo routerja brez kontrolnih znakov (razen \n), da ne krmili terminala.
func clean(_ s: String) -> String {
    String(String.UnicodeScalarView(s.unicodeScalars.filter {
        $0 == "\n" || !($0.value < 0x20 || (0x7f...0x9f).contains($0.value) || $0.value == 0x2028 || $0.value == 0x2029
                         || $0.properties.generalCategory == .format)  // tudi bidi, ničelna širina, ločilo vrstic
    }))
}
/// Besedilo prehoda v eni vrstici: brez znaka za novo vrstico, da ne ponaredi vrstice »Device:« ali »Status:«.
func oneLine(_ s: String) -> String { clean(s).replacingOccurrences(of: "\n", with: " ") }
func fail(_ s: String, code: Int32 = 1) -> Never { try? err.write(contentsOf: Data(("minigw: " + s + "\n").utf8)); exit(code) }

// MARK: shranjena povezava (Keychain ukaza; ne vsebuje je nobena datoteka)

struct Connection: Codable {
    var url: String
    var token: String
    var key: String?  // javni ključ routerja (Noise); niz »Copy Token« = <žeton>#<ključ>
    var device: String?  // zasebni ključ te naprave (Ed25519, base64url); router po njem dovoli Siri

    var isLocal: Bool { ["127.0.0.1", "localhost", "::1"].contains(URLComponents(string: url)?.host ?? "") }
}

/// Ime naprave za odobritev na prehodu: <uporabnik>@<ime računalnika> (Sharing → Computer Name), da se dva uporabnika
/// istega Maca razlikujeta. Prehod ga očisti (Noise.cleanName); je le oznaka.
func deviceName() -> String {
    "\(NSUserName())@\(Host.current().localizedName ?? ProcessInfo.processInfo.hostName)"
}

/// OS in različica za vrstico čakajoče naprave (glava x-minigw-client; starejši prehodi jo prezrejo). Izračunana:
/// globalne spremenljivke v main.swift se nastavijo po vrsti, minigwVersion pa je niže (sicer sesutje ob zagonu).
/// Le ASCII: URLSession pošlje druge znake v glavi kot Latin-1, ki ga prehod (UTF-8) zavrne (»Bad request header«).
var clientInfo: String { "macOS, minigw \(minigwVersion)" }

/// Oddaljen prehod: vse (Claude Code, minigw, mapa) gre šifrirano prek lokalnega proxyja; lokalno navaden HTTP.
var proxies: [NoiseProxy] = []
func route(_ p: Profile) -> Connection {
    switch routeResult(p) {
    case .success(let c): return c
    case .failure(let e): fail(e.message)
    }
}

struct RouteError: Error { let message: String }

func routeResult(_ p: Profile) -> Result<Connection, RouteError> {
    var c = p.conn
    guard !(c.isLocal && c.key == nil) else { return .success(c) }  // L3: s ključem prehoda tudi lokalno šifrirano
    if case let d = clientDevice(), c.device != d {  // en ključ naprave za ves odjemalec; kopija v profilu za starejši minigw
        c.device = d
        saveProfile(p.name, c)
    }
    let device = c.device.flatMap(Noise.fromBase64url).flatMap { try? Curve25519.Signing.PrivateKey(rawRepresentation: $0) }
        .map { (key: $0, name: deviceName()) }
    guard let k = c.key.flatMap(Noise.fromBase64url), let np = NoiseProxy(routerURL: c.url, routerKey: k, device: device, suite: .aesGCM) else {  // MGW2: tudi minigw serve
        return .failure(RouteError(message: "no gateway key for profile \(p.name): copy the token again (Mini Gateway → Copy Token) and run \(reconnectCmd(p.name))"))
    }
    np.project = proxyProject  // 0.6.0: the project of this folder (Project.swift); only the default profile's proxy ever has one
    do { try np.start() } catch { return .failure(RouteError(message: "cannot start the local encrypted proxy: \(error)")) }
    proxies.append(np)
    c.url = np.localURL
    return .success(c)
}

// MARK: profili (#17): »router« je prejšnja edina povezava = profil default, drugi »router:<ime>«; ključ naprave en

struct Profile { let name: String; let conn: Connection }

func keychainQuery(_ name: String = Profiles.defaultName) -> [String: Any] {
    [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service,
     kSecAttrAccount as String: name == Profiles.defaultName ? "router" : "router:" + name]
}

/// skip: profil, ki ga ukaz le našteje, izpusti z vrstico na stderr; sicer (profil v rabi) napaka.
func loadProfile(_ name: String, skip: Bool = false) -> Connection? {
    var q = keychainQuery(name)
    q[kSecReturnData as String] = true
    q[kSecMatchLimit as String] = kSecMatchLimitOne
    var item: CFTypeRef?
    let st = SecItemCopyMatching(q as CFDictionary, &item)
    let again = "run minigw disconnect --name \(name), then minigw connect again"
    if st == errSecInteractionNotAllowed || st == errSecAuthFailed {
        if skip { try? err.write(contentsOf: Data("minigw: profile \(name) left out: macOS would ask before minigw reads it from the Keychain\n".utf8)); return nil }
        fail("macOS would ask before minigw reads profile \(name) (the Keychain is locked, or the profile was saved by a minigw with another signature): unlock the Keychain, or \(again)")
    }
    if st == errSecItemNotFound { return nil }
    // profil v rabi, ki ga ni mogoče prebrati: napaka, ne tiho naslednji profil
    guard st == errSecSuccess, let d = item as? Data, let c = try? JSONDecoder().decode(Connection.self, from: d) else {
        if skip { try? err.write(contentsOf: Data("minigw: profile \(name) left out: it cannot be read from the Keychain (OSStatus \(st))\n".utf8)); return nil }
        fail("cannot read profile \(name) from the Keychain (OSStatus \(st)): \(again)")
    }
    return c
}

func saveProfile(_ name: String, _ c: Connection) {
    let data = try! JSONEncoder().encode(c)
    var st = SecItemUpdate(keychainQuery(name) as CFDictionary, [kSecValueData as String: data] as CFDictionary)
    if st == errSecItemNotFound {
        var add = keychainQuery(name)
        add[kSecValueData as String] = data
        st = SecItemAdd(add as CFDictionary, nil)
    }
    guard st == errSecSuccess else {
        fail("cannot save profile \(name) to the Keychain (OSStatus \(st)): unlock the login keychain and run minigw connect again")
    }
}

/// Imena profilov iz Keychain (le atributi, brez gesel).
func profileNames() -> [String] {
    var q: [String: Any] = [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service]
    q[kSecReturnAttributes as String] = true
    q[kSecMatchLimit as String] = kSecMatchLimitAll
    var items: CFTypeRef?
    guard SecItemCopyMatching(q as CFDictionary, &items) == errSecSuccess, let list = items as? [[String: Any]] else { return [] }
    let names = list.compactMap { a -> String? in
        guard let acc = a[kSecAttrAccount as String] as? String else { return nil }
        if acc == "router" { return Profiles.defaultName }
        guard acc.hasPrefix("router:") else { return nil }
        let n = String(acc.dropFirst(7))
        return Profiles.valid(n) && n != Profiles.defaultName ? n : nil
    }
    return Array(Set(names)).sorted()
}

var defaultProfileFile: URL { sharedFoldersFile.deletingLastPathComponent().appendingPathComponent("default-profile") }

/// Izbrani privzeti (minigw profiles default), sicer »default«, sicer prvi.
func defaultName(_ names: [String]) -> String {
    let n = ((try? String(contentsOf: defaultProfileFile, encoding: .utf8)) ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
    if names.contains(n) { return n }
    return names.contains(Profiles.defaultName) || names.isEmpty ? Profiles.defaultName : names[0]
}

/// --minigw-profile <ime>: cel ukaz le s tem prehodom.
var profileFlag: String?

/// minigw teče v agentu prehoda (MINIGW_AGENT_URL, žeton v datoteki MINIGW_AGENT_AUTH_FILE): le ta povezava, brez profilov,
/// proxyja, šifriranja in deljenja mape (prehod sam doda napravo, sejo in mapo klicatelja).
func agentConn() -> Connection? {
    let e = ProcessInfo.processInfo.environment
    // M3: žeton ni v okolju (drugi procesi istega uporabnika ga tam lahko preberejo)
    guard let u = e["MINIGW_AGENT_URL"], let f = e["MINIGW_AGENT_AUTH_FILE"], !f.isEmpty,
          let raw = FileManager.default.contents(atPath: f), raw.count <= 256,
          case let t = String(decoding: raw, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines), !t.isEmpty,
          let c = URLComponents(string: u),
          c.scheme == "http", c.host == "127.0.0.1", c.port != nil, c.user == nil, c.path.isEmpty || c.path == "/", c.query == nil
    else { return nil }  // I3: le vrata izvajanja na tem računalniku
    return Connection(url: u, token: t)
}

/// Shranjeni profili, privzeti prvi; z --minigw-profile le ta. V agentu prehoda le njegova povezava.
/// listing (status, models): neberljiv profil izpusti; sicer je privzeti (ali izbrani) v rabi in mora biti berljiv.
func loadProfiles(listing: Bool = false) -> [Profile] {
    if let c = agentConn() { return [Profile(name: "agent", conn: c)] }
    var names = profileNames()
    var def = defaultName(names)
    if let f = profileFlag {
        guard names.contains(f) else { fail("no profile \(f) (minigw profiles lists them)") }
        def = f; names = [f]
    }
    return ([def] + names.filter { $0 != def }).enumerated().compactMap { i, n in
        loadProfile(n, skip: i > 0 || listing && profileFlag == nil).map { Profile(name: n, conn: $0) }
    }
}

/// Ključ naprave: en za ves odjemalec, svoj vnos v Keychain (račun »device«, ista storitev in ista pravila dostopa kot
/// profili, zato ob nadgradnji brez novega vprašanja). disconnect ga ne odstrani, zato prehod ob novem connect vidi isto
/// napravo (odobritev, zgodovina); le minigw uninstall --purge. Prvič ga prenese iz profila (starejši minigw ga je hranil
/// le tam), sicer nov.
func deviceQuery() -> [String: Any] {
    [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service, kSecAttrAccount as String: "device"]
}

func clientDevice() -> String {
    var q = deviceQuery()
    q[kSecReturnData as String] = true
    q[kSecMatchLimit as String] = kSecMatchLimitOne
    var item: CFTypeRef?
    let st = SecItemCopyMatching(q as CFDictionary, &item)
    if st == errSecSuccess, let d = item as? Data, case let s = String(decoding: d, as: UTF8.self), !s.isEmpty { return s }
    guard st == errSecItemNotFound else {
        fail("cannot read the device key from the Keychain (OSStatus \(st)): unlock the login keychain and try again")
    }
    let names = profileNames(), def = defaultName(names)  // L3: privzeti prvi, nato po abecedi (kot Go)
    let d = ([def] + names.filter { $0 != def }).lazy.compactMap { loadProfile($0, skip: true)?.device }.first { !$0.isEmpty }
        ?? Noise.base64url(Curve25519.Signing.PrivateKey().rawRepresentation)
    var add = deviceQuery()
    add[kSecValueData as String] = Data(d.utf8)
    let s2 = SecItemAdd(add as CFDictionary, nil)
    guard s2 == errSecSuccess else { fail("cannot save the device key to the Keychain (OSStatus \(s2)): unlock the login keychain and try again") }
    return d
}

/// Ali vnos ključa naprave obstaja (le atributi, brez branja ključa).
func deviceStored() -> Bool { SecItemCopyMatching(deviceQuery() as CFDictionary, nil) == errSecSuccess }

/// »192.168.1.20«, »192.168.1.20:8765«, »mini.local«, »http://…« → osnovni URL.
func normalize(_ s: String) -> String {
    var u = s.contains("://") ? s : "http://" + s
    if u.hasSuffix("/") { u.removeLast() }
    if let comps = URLComponents(string: u), comps.port == nil { u += ":8765" }
    return u
}

// MARK: HTTP do routerja

func get(_ c: Connection, _ path: String) -> (Int, [String: Any]?) {
    guard URL(string: c.url + path) != nil else { fail("invalid gateway URL \(c.url)") }
    let (s, d) = call(c, "GET", path, timeout: 5)
    return (s, d.flatMap { try? JSONSerialization.jsonObject(with: $0) as? [String: Any] })
}

/// Največji odgovor routerja v pomnilniku (datoteka do 64 MB + glave); router ni zaupanja vreden.
let maxReply = 80 << 20

/// Poljubna zahteva; telo odgovora kot Data (0 = ni povezave). Telo gre najprej v začasno datoteko, ne v pomnilnik.
func call(_ c: Connection, _ method: String, _ path: String, _ headers: [String: String] = [:], _ body: Data? = nil,
          timeout: TimeInterval) -> (Int, Data?) {
    if agentConn() != nil {  // v agentu prehoda: vrata izvajanja, po potrebi prek posrednika sandboxa
        var status = 0, data = Data()
        _ = agentHTTP(c, method, path, body: body, onHead: { status = $0 }) { if data.count < maxReply { data.append($0) } }
        return (status, status == 0 ? nil : data)
    }
    var r = URLRequest(url: URL(string: c.url + path)!, timeoutInterval: timeout)
    r.httpMethod = method
    r.httpBody = body
    r.setValue("Bearer \(c.token)", forHTTPHeaderField: "authorization")
    r.setValue(clientInfo, forHTTPHeaderField: "x-minigw-client")
    for (k, v) in headers { r.setValue(v, forHTTPHeaderField: k) }
    let done = DispatchSemaphore(value: 0)
    var result: (Int, Data?) = (0, nil)
    Profiles.session.downloadTask(with: r) { file, resp, _ in  // L2: brez preusmeritev
        let size = file.flatMap { try? $0.resourceValues(forKeys: [.fileSizeKey]).fileSize } ?? 0
        result = ((resp as? HTTPURLResponse)?.statusCode ?? 0, size <= maxReply ? file.flatMap { try? Data(contentsOf: $0) } : nil)
        done.signal()
    }.resume()
    done.wait()
    return result
}

/// Trenutna mapa za claude -p na Mac miniju: router jo priklopi (mount_webdav), minigw streže datoteke.
/// Mac mini odjemalca ne doseže, zato vse teče po povezavah, ki jih odpre minigw (long poll).
/// --minigw-work=sync: namesto priklopa router dobi kopijo (Sync); pred agentom jo minigw posodobi, po njem prevzame spremembe.
/// #78 (kot Go held): vrstice o vejah med claude -p s tokom počakajo na konec odgovora: skill zaupa le vrstici na stderr
/// po odgovoru (vgnezden model lahko vrstico s tem besedilom izpiše v odgovoru).
let held = OSAllocatedUnfairLock(initialState: (on: false, lines: [String]()))

/// Zadržane vrstice o vejah, ko je odgovor izpisan; nove gredo odslej takoj.
func releaseHeld() {
    let lines = held.withLock { h in
        defer { h = (false, []) }
        return h.lines
    }
    for l in lines { try? err.write(contentsOf: Data(("minigw: " + oneLine(l) + "\n").utf8)) }
}

final class ShareClient: @unchecked Sendable {
    let c: Connection, session: String, root: URL, readOnly: Bool, kind: String  // direct, sync, native, native-direct, worktree
    let top: String?  // worktree: koren repozitorija git
    var sync: Bool { kind == "sync" }
    var native: Bool { kind == "native" || kind == "native-direct" }
    var branches = false  // native v repozitoriju git: agenti na svojih vejah (odgovor prehoda)
    var locked = false    // native v mapi sami: en pisoči agent naenkrat (starejši prehod tega ne pošlje)
    var capped: [String] = []  // #60: agenti, ki zaradi omejitve prehoda le berejo (starejši prehod tega ne pošlje)
    var worktree: Bool { kind == "worktree" }
    var refusal = ""  // zakaj router mape ni sprejel
    private var gitWatch: GitWatch?  // #116 B1: direct: the repository at the start (GitWatch.swift)
    static let gitDrainWait: TimeInterval = 30  // how long the end report waits for the requests that are running
    static let writeMethods: Set<String> = ["PUT", "DELETE", "MKCOL", "MOVE", "COPY", "PROPPATCH", "LOCK"]
    /// The wait before the next long poll; tests replace it. How long is SharePoll's decision.
    var pause: (TimeInterval) -> Void = { Thread.sleep(forTimeInterval: $0) }
    private let lock = NSLock()
    private var current = ""
    var key: String { lock.withLock { current } }
    private let syncLock = NSLock()
    private var folderLock: FolderLock?  // #82: branje deljeno, pisanje, sync in worktree izključno, tudi med procesi (start)
    private var synced: [String: Sync.Entry] = [:]  // manifest ob zadnjem prenosu (zgoščevanje, spori)
    private var sent: [String: Set<String>] = [:]   // pot → različice, ki jih je router dobil od tega odjemalca (#20)
    private var reported: Set<String> = []          // že javljene prevelike datoteke
    private var snaps: [String] = []                // worktree: posnetki, poslani prehodu (začetek dela agenta)
    private var nestedSnaps: [String: [String]] = [:]  // worktree: ugnezdeni repozitorij (pot) → njegovi poslani posnetki
    var conv = Worktree.Conv()                       // worktree (#66): pogovor (Worktree.conversation); prazen = brez nadaljevanja
    var gateway = ""                                 // worktree (#66): prehod (naslov profila); pogovor nadaljuje le na istem
    private var chain: [String: Worktree.ConvRecord]?       // worktree (#66): poslani posnetek ali vrh → veriga (nil = še ni odločeno)
    private var contTip: String?                     // worktree (#66): vrh, iz katerega začnejo vsi agenti zagona (nil = iz mape)
    private var contRec: Worktree.ConvRecord?
    private var unpulled = false                    // spremembe agenta, ki niso bile prevzete in potrjene

    init(_ c: Connection, session: String, root: URL, readOnly: Bool, kind: String, top: String? = nil) {
        self.c = c; self.session = session; self.root = root; self.readOnly = readOnly; self.kind = kind; self.top = top
    }

    func register() -> Bool {
        var h = ["x-claude-mini-session": session, "x-claude-mini-cwd": root.path, "x-share-key": key,
                 "x-share-mode": readOnly ? "ro" : "rw", "x-claude-mini-work": native ? "native" : kind]
        if kind == "native-direct" { h["x-native-inplace"] = "1" }  // agenti v mapi sami (starejši prehod to že dela)
        if worktree { h["x-worktree-top"] = top ?? "" }
        if native {  // vsaka registracija (tudi po ponovnem zagonu routerja) z novim dokazom
            let (proof, why) = nativeProof(c, root.path)
            guard let proof else { refusal = why; return false }
            h.merge(proof) { $1 }
        }
        let (s, d) = call(c, "POST", "/minigw/share", h, timeout: 10)
        let o = d.flatMap { try? JSONSerialization.jsonObject(with: $0) as? [String: Any] }
        guard s == 200, let k = o?["key"] as? String else {
            if refusal.isEmpty { refusal = ((o?["error"] as? [String: Any])?["message"] as? String).map(oneLine) ?? "HTTP \(s)" }
            return false
        }
        lock.withLock { current = k }
        branches = o?["branches"] as? Bool == true
        locked = o?["lock"] as? Bool == true
        capped = o?["capped"] as? [String] ?? []
        return true
    }

    func unregister() {
        if let g = gitWatch {  // #116 B1: what the agent did in the owner's repository
            gitWatch = nil
            // No more writes, then wait for the ones running (the exclusive folder lock: a request holds it shared or exclusive for its whole run, and a write that gets it after
            // `closeWrites` was called is refused), then audit and restore while nothing can write. Lock order as in work(): the folder lock, never syncLock.
            folderLock?.closeWrites()
            g.finish(under: folderLock, wait: Self.gitDrainWait)
        }
        guard !key.isEmpty else { return }; _ = call(c, "DELETE", "/minigw/share", ["x-share-key": key], timeout: 3)
    }

    private var rootID: [UInt64]?  // L6 (#84): istovetnost korena ob start; nil = ni znana ali ni preverjena → vsi posli zavrnjeni

    /// checked: istovetnost, ki jo je preveril cwdShareAllowed; drugačen koren ob start (zamenjava) ni deljen (#84).
    func start(checked: [UInt64]?, workers: Int = 4) {
        rootID = SharedFolders.fileID(root.path)
        if rootID != checked {
            rootID = nil
            try? FileHandle.standardError.write(contentsOf: Data("minigw: not sharing \(root.path) (the folder changed after it was checked)\n".utf8))
        }
        folderLock = rootID.map { FolderLock(id: $0) }
        if kind == "direct", !readOnly, rootID != nil { gitWatch = GitWatch.begin(root.path) }  // direct mode: the agent can commit (#116 B1)
        else if rootID != nil { GitWatch.recoverAtStart(root.path) }  // a run of this folder that did not finish, whatever mode it had
        for _ in 0..<workers { Thread { self.work() }.start() }
    }

    private func work() {
        var pollDelay: TimeInterval = 0  // vsak delavec svoj: ena obljuba ne upočasni drugih
        while true {
            let k = key
            let start = Date()
            let (s, d) = call(c, "GET", "/minigw/share/next", ["x-share-key": k], timeout: 40)
            let elapsed = Date().timeIntervalSince(start)
            // An answer that is not a job is a failure: wait before asking again, never a tight loop.
            func failed(_ status: Int) {
                let w = SharePoll.decide(status: status, hasJob: false, elapsed: elapsed, delay: pollDelay)
                pollDelay = w.delay
                if w.wait > 0 { pause(w.wait) }
            }
            switch s {
            case 200:
                guard let d, let job = try? JSONDecoder().decode(DAVJob.self, from: d), !job.id.isEmpty else { failed(200); continue }
                // Router ni zaupanja vreden: Sync.clientJob odloči po načinu (glej tam).
                let r: DAVResponse
                // L6 (#84): koren zamenjan med sejo → vsi posli (WebDAV, sync, worktree) zavrnjeni
                if rootID == nil || SharedFolders.fileID(root.path) != rootID { r = DAVResponse(403) } else {
                    switch Sync.clientJob(job.method, kind: kind, readOnly: readOnly, write: Self.writeMethods.contains(job.method)) {
                    case .note: r = syncLock.withLock { noteJob(job) }
                    // sync in worktree do roka posla prehoda; SYNC-PUSH mapo le bere
                    case .worktreePush: r = locked(true, FolderLock.syncWait) { syncLock.withLock { wtPush(k, job) } }
                    case .worktreePull: r = locked(true, FolderLock.worktreePullWait) { syncLock.withLock { wtPull(k, job) } }
                    case .syncPush: r = locked(false, FolderLock.syncWait) { DAVResponse(syncLock.withLock { push(k) } ? 200 : 500) }
                    case .syncPull: r = locked(true, FolderLock.syncWait) { DAVResponse(syncLock.withLock { pull(k) } ? 200 : 500) }
                    case .webDAV:
                        r = locked(Self.writeMethods.contains(job.method)) {
                            WebDAV.handle(method: job.method, path: job.path, headers: job.headers, body: job.body, root: root, prefix: job.prefix)
                        }
                    case nil: r = DAVResponse(403)
                    }
                }
                guard let body = try? JSONEncoder().encode(DAVReply(id: job.id, response: r)) else { failed(200); continue }
                _ = call(c, "POST", "/minigw/share/reply", ["x-share-key": k, "content-type": "application/json"], body, timeout: 120)
                pollDelay = 0
            case 204:
                let w = SharePoll.decide(status: 204, hasJob: false, elapsed: elapsed, delay: pollDelay)
                pollDelay = w.delay
                if w.wait > 0 { pause(w.wait) }  // an instant 204 is not a long poll
            case 404:
                if sync, syncLock.withLock({ unpulled }) {  // nova registracija: router ne pozna več nepotrjenih sprememb
                    note("the gateway restarted; the agent's changes that were not copied back may be overwritten by the next sync")
                }
                _ = register()  // router se je znova zagnal
                pollDelay = 0
                pause(1)
            default:
                pause(2)        // router nedosegljiv: poskusi znova po 2 s kot doslej; rast zamika je le za odgovore, ki niso posel
            }
        }
    }

    /// #82: posel pod zaklepom mape; drug proces ga drži predolgo → 503 z besedilom.
    private func locked(_ exclusive: Bool, _ wait: TimeInterval? = nil, _ job: () -> DAVResponse) -> DAVResponse {
        guard let folderLock else { return DAVResponse(403) }
        return folderLock.respond(exclusive: exclusive, wait: wait, rootOK: { SharedFolders.fileID(root.path) == rootID }, job)
    }

    private func note(_ s: String) { try? err.write(contentsOf: Data(("minigw: " + oneLine(s) + "\n").utf8)) }

    private func noteAfter(_ s: String) {
        let waits = held.withLock { h in
            if h.on { h.lines.append(s) }
            return h.on
        }
        if !waits { note(s) }
    }

    /// Sporočilo prehoda v eni vrstici; native z git: dostavljena veja (preverjeno ime in SHA) kot vrstica o veji.
    private func noteJob(_ job: DAVJob) -> DAVResponse {
        let n = (try? JSONSerialization.jsonObject(with: job.body)) as? [String: Any]
        let nested = n?["nested"] as? String
        if native, let b = n?["branch"] as? String, let base = n?["base"] as? String, nested == nil, Worktree.delivered(root: root.path, branch: b, base: base) {
            branchNote(b, base)
        } else if native, let b = n?["branch"] as? String, let base = n?["base"] as? String, let p = nested, Worktree.validNestedPath(p),
                  let top = Worktree.toplevel(root.path), Worktree.nestedInside(top: top, p), Worktree.delivered(root: top + "/" + p, branch: b, base: base) {
            branchNote(b, base, nested: p)  // A: ugnezden repozitorij v native (pot in veja preverjena tu)
        } else {
            try? err.write(contentsOf: Data((Profiles.gatewayNote(n?["message"] as? String ?? "") + "\n").utf8))
        }
        return DAVResponse(200)
    }

    /// Vrstica o veji enkrat na vejo, repozitorij in začetek v zagonu (pod syncLock).
    private func branchNote(_ branch: String, _ base: String, nested: String? = nil) {
        if reported.insert("branch:\(nested ?? ""):\(branch)@\(base)").inserted {
            noteAfter(Worktree.branchLine(branch: branch, base: base, nested: nested))
        }
    }

    /// worktree (kot Go wtPush): posnetki vrhnjega in ugnezdenih repozitorijev (brez spremembe indeksa ali vej) in bundli
    /// manjkajočih objektov po delih do 32 MB (ugnezdeni z x-nested); starejši prehod brez »nested«: napaka, ne brez njih.
    private func wtPush(_ k: String, _ job: DAVJob) -> DAVResponse {
        let req = (try? JSONSerialization.jsonObject(with: job.body) as? [String: Any]) ?? [:]
        let have = req["have"] as? [String] ?? [], nestedHave = req["nested"] as? [String: Any]
        guard let top else { return DAVResponse(500) }
        let r = Worktree.snapshots(top: top, gateway: nestedHave != nil)
        if let f = r.failure {
            if reported.insert(f.key).inserted { note(f.message) }
            return DAVResponse(500)
        }
        // #66: isti pogovor nadaljuje na vrhu svoje zadnje veje. Odločitev enkrat na zagon (prvi WORKTREE-PUSH): vsi
        // agenti zagona začnejo iz istega začetka, neodvisno od vrstnega reda.
        var snap = r.snap
        if chain == nil {
            chain = [:]
            let c = Worktree.continueFrom(top: top, conv: conv.from, gateway: gateway, snap: snap, nested: !r.nested.isEmpty)
            if let m = c.message { note(m) }
            if let tip = c.tip, let rec = c.record { contTip = tip; contRec = Worktree.chain(top: top, base: rec.base, snap: snap) }
        }
        if let tip = contTip, let rec = contRec {
            snap = tip; chain?[tip] = rec
        } else if chain?[snap] == nil {
            chain?[snap] = Worktree.chain(top: top, base: snap, snap: snap)
        }
        guard upload(k, top, snap, have, 0) else { return DAVResponse(500) }
        for (i, n) in r.nested.enumerated() {
            guard upload(k, top + "/" + n.path, n.snapshot, nestedHave?[Worktree.nestedKey(n.path)] as? [String] ?? [], i + 1) else { return DAVResponse(500) }
        }
        snaps.append(snap)
        if snaps.count > 64 { snaps.removeFirst() }
        for n in r.nested {
            nestedSnaps[n.path, default: []].append(n.snapshot)
            if nestedSnaps[n.path]!.count > 64 { nestedSnaps[n.path]!.removeFirst() }
        }
        let nested = r.nested.map { ["path": $0.path, "snapshot": $0.snapshot] }
        return DAVResponse(200, [:], (try? JSONSerialization.data(withJSONObject: ["snapshot": snap, "nested": nested] as [String: Any])) ?? Data())
    }

    /// Bundle posnetka repozitorija dir brez objektov, ki jih zrcalo ima, po delih do 32 MB (idx > 0: ugnezden).
    private func upload(_ k: String, _ dir: String, _ snap: String, _ have: [String], _ idx: Int) -> Bool {
        let file = FileManager.default.temporaryDirectory.appendingPathComponent("minigw-\(UUID().uuidString).bundle")
        defer { try? FileManager.default.removeItem(at: file) }
        guard let made = Worktree.bundle(top: dir, snapshot: snap, have: have, to: file) else { note("worktree: git bundle failed"); return false }
        guard made, let h = FileHandle(forReadingAtPath: file.path) else { return true }
        defer { try? h.close() }
        var part = 0
        while let d = try? h.read(upToCount: 32 << 20), !d.isEmpty {
            let headers = Worktree.nestedHeader(["x-share-key": k, "x-part": String(part)], idx)
            guard call(c, "PUT", "/minigw/worktree/bundle", headers, d, timeout: 600).0 == 204 else {
                note("worktree: upload to the gateway failed"); return false
            }
            part += 1
        }
        return true
    }

    /// worktree: veja agenta iz routerja le kot ref (Worktree.fetch: fsck, brez hookov, podmodulov, checkouta); ugnezdeni
    /// (le poti, ki jih je ta odjemalec poslal) vsak v svoj repozitorij. nestedOnly: vrhnja veja se ni spremenila.
    private func wtPull(_ k: String, _ job: DAVJob) -> DAVResponse {
        let req = (try? JSONSerialization.jsonObject(with: job.body) as? [String: Any]) ?? [:]
        guard let top, let branch = req["branch"] as? String, Worktree.validBranch(branch) else { return DAVResponse(403) }
        var ok = req["nestedOnly"] as? Bool == true || fetchResult(k, top, nil, branch, 0)
        for (i, n) in ((req["nested"] as? [[String: Any]]) ?? []).enumerated() {
            guard let p = n["path"] as? String, nestedSnaps[p] != nil else {
                note("worktree: the gateway named a nested repository minigw did not send; ignored"); ok = false; continue
            }
            ok = fetchResult(k, top + "/" + p, p, branch, i + 1) && ok
        }
        return DAVResponse(ok ? 200 : 500)
    }

    /// Rezultat idx (0 = vrhnji) s prehoda kot veja v repozitorij dir (rel: pot ugnezdenega).
    private func fetchResult(_ k: String, _ dir: String, _ rel: String?, _ branch: String, _ idx: Int) -> Bool {
        let what = rel.map { "\(branch) of the nested repository \(oneLine($0))" } ?? branch
        if let rel, let top, !Worktree.nestedInside(top: top, rel) {  // N2: povezava v poti ali repozitorij zunaj mape
            note("worktree: the nested repository \(oneLine(rel)) is no longer a git repository here; \(branch) was not fetched into it"); return false
        }
        let (s, d) = call(c, "GET", "/minigw/worktree/result", Worktree.nestedHeader(["x-share-key": k], idx), timeout: 600)
        guard s == 200, let d else {  // L5: razlog prehoda (prevelik klon ali veja), sicer status
            let why = d.flatMap { try? JSONSerialization.jsonObject(with: $0) as? [String: Any] }.flatMap { ($0["error"] as? [String: Any])?["message"] as? String }
            note("worktree: cannot get \(what) from the gateway: \(why.map(oneLine) ?? "HTTP \(s)")"); return false
        }
        let file = FileManager.default.temporaryDirectory.appendingPathComponent("minigw-\(UUID().uuidString).bundle")
        defer { try? FileManager.default.removeItem(at: file) }
        guard (try? d.write(to: file)) != nil else { return false }
        if let why = Worktree.fetch(top: dir, bundle: file, branch: branch) {
            note("worktree: " + (rel.map { "nested repository \(oneLine($0)): " } ?? "") + why); return false
        }
        let sent = Worktree.agentBase(top: dir, branch: branch, sent: rel.flatMap { nestedSnaps[$0] } ?? snaps)
        if let rel {
            branchNote(branch, sent, nested: rel)
        } else {
            let (base, continued) = Worktree.remember(top: dir, conv: conv, gateway: gateway, branch: branch, sent: sent, chain: chain ?? [:])
            if !continued {
                branchNote(branch, base)
            } else if reported.insert("branch::\(branch)@\(base)").inserted {
                noteAfter(Worktree.continuedLine(branch: branch, base: base))
            }
        }
        return true
    }

    /// Pred agentom: manifest k routerju, nato datoteke, ki jih potrebuje.
    private func push(_ k: String) -> Bool {
        var (files, skipped) = Sync.scan(root, previous: synced, trusted: true)
        if reported.insert("gitignore").inserted, let msg = Sync.gitignoreNotice(Sync.gitignoreHidden(root)) { note(msg) }
        for p in skipped where reported.insert(p).inserted { note("not synced (larger than 64 MB): \(p)") }
        for p in Sync.caseCollisions(Set(files.keys)) {  // #2
            files[p] = nil
            if reported.insert("case:" + p).inserted { note("not synced: \(p) differs from another file only in upper and lower case") }
        }
        guard let body = try? JSONEncoder().encode(Array(files.values)) else { return false }
        let (s, d) = call(c, "POST", "/minigw/sync/manifest", ["x-share-key": k, "content-type": "application/json"], body, timeout: 300)
        let reply = s == 200 ? d.flatMap { try? JSONSerialization.jsonObject(with: $0) as? [String: Any] } : nil
        guard let need = reply?["need"] as? [String] else {
            let msg = d.flatMap { try? JSONSerialization.jsonObject(with: $0) as? [String: Any] }.flatMap { ($0["error"] as? [String: Any])?["message"] as? String }
            note(msg.map { "sync to the gateway failed: \($0)" } ?? "sync to the gateway failed (HTTP \(s))"); return false
        }
        // Neuspešen prenos in »kept« (router je obdržal agentovo različico): stanje poti ostane staro, da prevzem zazna spor.
        var next = files
        for p in reply?["kept"] as? [String] ?? [] {
            next[p] = synced[p]
            note("the agent's change to \(p) is not copied back yet; kept on the gateway")
        }
        for p in need {
            guard files[p] != nil, Sync.resolve(p, root: root) != nil, let data = Sync.readShared(root, p) else { next[p] = synced[p]; continue }
            let (st, _) = call(c, "PUT", "/minigw/sync/file", ["x-share-key": k, "x-sync-path": Sync.encode(p)], data, timeout: 300)
            if st != 204 {
                next[p] = synced[p]
                note(st == 409 ? "sync: \(p) changed during sync; it goes with the next request" : "cannot sync \(p) (HTTP \(st))")
            }
        }
        synced = next
        for (p, e) in next { if (sent[p]?.count ?? 0) > 64 { sent[p] = [] }; sent[p, default: []].insert(e.sha256) }
        return true
    }

    /// Po agentu: spremembe kopije v mapo (spori → <ime>.minigw-conflict).
    private func pull(_ k: String) -> Bool {
        let (s, d) = call(c, "GET", "/minigw/sync/changes", ["x-share-key": k], timeout: 300)
        guard s == 200, let d, let ch = try? JSONDecoder().decode(Sync.Changes.self, from: d) else {
            note("cannot get the agent's changes from the gateway (HTTP \(s))"); unpulled = true; return false
        }
        let known = sent
        let (notes, done) = Sync.apply(ch, root: root, state: &synced, known: { p, sha in known[p]?.contains(sha) == true }) { p in
            let (st, data) = call(c, "GET", "/minigw/sync/file", ["x-share-key": k, "x-sync-path": Sync.encode(p)], timeout: 300)
            return st == 200 ? data : nil
        }
        notes.forEach(note)
        // Potrditev: router šele zdaj šteje te spremembe za prevzete; ostale pošlje znova.
        unpulled = done.count < ch.changed.count + ch.deleted.count
        if !done.isEmpty, let body = try? JSONEncoder().encode(done),
           call(c, "POST", "/minigw/sync/ack", ["x-share-key": k, "content-type": "application/json"], body, timeout: 60).0 != 204 {
            note("the gateway did not confirm the copied-back changes; they come again next time")
            unpulled = true
        }
        if let line = Sync.summary(ch, notes: notes) { note(line) }
        return true
    }
}

/// native: router zapiše označbo v svojo mapo, minigw jo prebere skozi priklop SMB → glave za dokaz; sicer razlog.
func nativeProof(_ c: Connection, _ cwd: String) -> (proof: [String: String]?, why: String) {
    guard let m = Native.detect(cwd: cwd, override: ProcessInfo.processInfo.environment["MINIGW_NATIVE_MOUNT"]) else {
        return (nil, "\(cwd) is not on an SMB share (set MINIGW_NATIVE_MOUNT=<share>=<mount folder> if it is)")
    }
    let body = try? JSONSerialization.data(withJSONObject: ["share": m.share, "path": m.path])
    let (s, d) = call(c, "POST", "/minigw/native", ["content-type": "application/json"], body, timeout: 10)
    let o = d.flatMap { try? JSONSerialization.jsonObject(with: $0) as? [String: Any] }
    guard s == 200, let id = o?["id"] as? String, let file = o?["file"] as? String, file == ".minigw-native-" + id, Native.validMarker(file) else {
        let msg = ((o?["error"] as? [String: Any])?["message"] as? String).map(oneLine)
        return (nil, s == 404 ? "the gateway does not support native mode" : msg ?? "the gateway refused native mode (HTTP \(s))")
    }
    for _ in 0..<25 {  // SMB: nova datoteka je lahko vidna z zamikom (predpomnilnik imenika)
        if let v = Native.readMarker(URL(fileURLWithPath: cwd).appendingPathComponent(file)) {
            return (["x-native-id": id, "x-native-proof": v], "")
        }
        usleep(200_000)
    }
    _ = call(c, "DELETE", "/minigw/native", ["x-native-id": id], nil, timeout: 5)  // označba ne ostane v mapi do TTL
    return (nil, "\(cwd) is not the gateway's folder \(m.share)/\(m.path) (its check file is not visible here)")
}

/// minigw run: ukaz v mapi na routerju; izhod in izhodna koda kot pri lokalnem zagonu (255 = povezava prekinjena).
func runRemote(_ c: Connection, _ argv: [String], _ proof: [String: String]) -> Int32 {
    var r = URLRequest(url: URL(string: c.url + "/minigw/run")!, timeoutInterval: 120)  // router pošlje »p« vsakih 15 s
    r.httpMethod = "POST"
    r.httpBody = try? JSONSerialization.data(withJSONObject: ["argv": argv])
    r.setValue("Bearer \(c.token)", forHTTPHeaderField: "authorization")
    r.setValue("application/json", forHTTPHeaderField: "content-type")
    for (k, v) in proof { r.setValue(v, forHTTPHeaderField: k) }
    final class Box: @unchecked Sendable { var code: Int32 = 255 }
    let box = Box(), done = DispatchSemaphore(value: 0)
    Task {
        defer { done.signal() }
        do {
            let (bytes, resp) = try await Profiles.session.bytes(for: r)
            guard (resp as? HTTPURLResponse)?.statusCode == 200 else {
                var d = Data()
                for try await b in bytes { d.append(b); if d.count > 1 << 16 { break } }
                let msg = ((try? JSONSerialization.jsonObject(with: d) as? [String: Any])?["error"] as? [String: Any])?["message"] as? String
                try? err.write(contentsOf: Data("minigw: \(oneLine(msg ?? "the router answered HTTP \((resp as? HTTPURLResponse)?.statusCode ?? 0)"))\n".utf8))
                return
            }
            let (ttyOut, ttyErr) = (isatty(1) == 1, isatty(2) == 1)  // terminal: le barve, brez drugih zaporedij routerja
            var (fOut, fErr) = (Native.TerminalFilter(), Native.TerminalFilter())
            for try await line in bytes.lines {
                let v = String(line.dropFirst(2))
                if line.hasPrefix("o "), let d = Data(base64Encoded: v) { try? out.write(contentsOf: ttyOut ? fOut.feed(d) : d) }
                else if line.hasPrefix("e "), let d = Data(base64Encoded: v) { try? err.write(contentsOf: ttyErr ? fErr.feed(d) : d) }
                else if line.hasPrefix("x "), let n = Int32(v) { box.code = n; break }  // zadnji okvir: ne čaka na EOF povezave
            }
        } catch { try? err.write(contentsOf: Data("minigw: lost the connection to the gateway: \(error.localizedDescription)\n".utf8)) }
    }
    done.wait()
    return box.code
}

func requireProfile() -> Profile {
    guard let p = loadProfiles().first else { fail("not connected; run: minigw connect <host[:port]> --token <token>") }
    return p
}

/// Razlog, zakaj odgovor routerja ni 200 (status, telo napake): 401 = žeton, 403 = naprava še ni dovoljena
/// (sporočilo prehoda z navodili ostane), 0 = ni povezave. Isto besedilo v odjemalcu Go.
func failureReason(_ s: Int, _ body: [String: Any]?, _ name: String) -> String {
    let msg = ((body?["error"] as? [String: Any])?["message"] as? String).map(oneLine) ?? ""
    switch s {
    case 0: return "gateway not reachable"
    case 401: return "token rejected: copy the token again (Mini Gateway → Settings → General → Copy Token) and run " + reconnectCmd(name)
    case 403: return "device not approved" + (msg.isEmpty ? "" : ": " + msg)
    default: return "gateway answered HTTP \(s)" + (msg.isEmpty ? "" : ": " + msg)
    }
}

/// ID te naprave, kot ga prehod pokaže za odobritev: javni ključ Ed25519 (base64url, 43 znakov).
func deviceID(_ c: Connection) -> String? {
    c.device.flatMap(Noise.fromBase64url).flatMap { try? Curve25519.Signing.PrivateKey(rawRepresentation: $0) }
        .map { Noise.base64url($0.publicKey.rawRepresentation) }
}

/// The member route's 403 naming the device list as the missing condition.
func notOnDeviceList(_ answer: (Int, [String: Any]?)) -> Bool {
    guard answer.0 == 403, let error = answer.1?["error"] as? [String: Any] else { return false }
    return ((error["message"] as? String) ?? "").contains("not on the gateway's device list")
}

/// Naslov, dosegljivost, ponudniki, število modelov, ID naprave in razlog enega profila; true = povezan
/// (prehod dosegljiv, žeton sprejet, naprava odobrena).
/// The version in the health answer, or why there is none (a gateway older than 0.5.20 does not send it).
func gatewayVersion(_ ready: [String: Any]?) -> String {
    let v = ready?["version"] as? String ?? ""
    return v.isEmpty || v.contains(where: { !"0123456789.".contains($0) }) ? "unknown (older than 0.5.20)" : v
}

func profileStatus(_ p: Profile) -> Bool {
    let c: Connection
    switch routeResult(p) {
    case .success(let r): c = r
    case .failure(let e):
        say("Gateway:   \(p.conn.url) (\(oneLine(e.message)))")
        say("Status:    \(oneLine(e.message))")
        return false
    }
    let (s, ready) = get(c, "/health/ready")
    say("Gateway:   \(p.conn.url) (\(s == 200 ? "reachable" : s == 0 ? "unreachable" : "HTTP \(s)")\(p.conn.isLocal && p.conn.key == nil ? "" : ", encrypted"))")
    if s == 200, ready?["providers"] != nil { say("Version:   minigw \(minigwVersion), gateway \(gatewayVersion(ready))") }  // providers (and the version) only with an accepted token
    if let pr = ready?["providers"] as? [String: Bool] {
        say("Providers: " + pr.keys.sorted().map { "\(oneLine($0)) \(pr[$0]! ? "✓" : "✗")" }.joined(separator: ", "))
    }
    let (ms, models) = get(c, "/v1/models")
    if ms == 200 && s == 200 { say("Models:    \((models?["data"] as? [Any])?.count ?? 0)") }  // sicer razlog le v vrstici Status
    if p.conn.key != nil, let id = deviceID(c) {
        var state = ms == 200 ? "approved" : ms == 403 ? "waiting for approval" : "approval unknown"
        // A client on the gateway computer is accepted without being on the device list, but projects need the list.
        if ms == 200, p.conn.isLocal, notOnDeviceList(get(c, "/minigw/v1/projects")) {
            state = "local client; not on the device list: no project access"
        }
        say("Device:    \(id) (\(state))")
    }
    let bad = ms != 200 ? ms : s
    say("Status:    " + (bad == 200 ? "connected" : failureReason(bad, bad == ms ? models : ready, p.name)))
    return bad == 200
}

/// Ukaz za nov žeton tega profila (--name le, če ni »default«; kot Go reconnectCmd).
func reconnectCmd(_ name: String) -> String {
    name.isEmpty || name == Profiles.defaultName ? "minigw reconnect" : "minigw reconnect --name \(name)"
}

/// minigw reconnect: nov žeton za obstoječ profil; naslov, ključ prehoda (če ga vrstica nima) in ključ naprave ostanejo,
/// zato prehod vidi isto napravo. Nato kot minigw status (izhod 1 = ni povezan).
func reconnectCommand(_ a: [String]) -> Never {
    let usage = "usage: minigw reconnect [--name <profile>] [--token <token> | --token -]   (no --token or - reads it from stdin or the terminal)"
    var name = profileFlag ?? defaultName(profileNames()), token = "", i = 0
    while i < a.count {
        guard i + 1 < a.count, ["--name", "--token"].contains(a[i]) else { fail(usage) }
        if a[i] == "--name" { name = a[i + 1] } else { token = a[i + 1] }
        i += 2
    }
    guard Profiles.valid(name) else { fail("invalid --name \(name) (lowercase letters, digits and -, up to 32)") }
    guard let saved = loadProfile(name) else { fail("no profile \(name); run: minigw connect <host[:port]> --name \(name) --token -") }
    if token.isEmpty || token == "-" { token = readKey("new gateway token") }  // F3: s stdin ali brez odmeva, ne v argv
    guard let n = Profiles.newToken(token, key: saved.key) else {
        fail("the token is empty or incomplete: copy it again (Mini Gateway → Settings → General → Copy Token)")
    }
    var c = saved
    c.token = n.token; c.key = n.key; c.device = clientDevice()
    saveProfile(name, c)
    say("Saved the new token for profile \(name)")
    exit(profileStatus(Profile(name: name, conn: c)) ? 0 : 1)
}

/// Modeli enega prehoda ali razlog, zakaj jih ni.
func fetchModels(_ c: Connection, _ name: String) -> ([[String: Any]]?, String) {
    let (s, m) = get(c, "/v1/models")
    return s == 200 ? (m?["data"] as? [[String: Any]] ?? [], "") : (nil, failureReason(s, m, name))
}

// MARK: deljene mape

/// Mape zunaj domače, ki jih uporabnik deli z »minigw share add« (enako kot odjemalec Go na macOS).
let sharedFoldersFile = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
    .appendingPathComponent("minigw/shared-folders")

func sharedFolders() -> [SharedFolders.Entry] {
    SharedFolders.parse((try? String(contentsOf: sharedFoldersFile, encoding: .utf8)) ?? "")
}

/// #84: mapa s seznama za cwd ob uporabi. Mapo, ki je shareRefusal zdaj zavrne (dodana pred 0.5.25), pove enkrat in je
/// ne deli (kot sharedFolderFor v Go).
var refusedShares: Set<String> = []
func savedShare(_ cwd: String) -> SharedFolders.Entry? {
    let (e, refused) = SharedFolders.lookupAllowed(sharedFolders(), cwd: cwd)
    if let refused, refusedShares.insert(refused).inserted { try? FileHandle.standardError.write(contentsOf: Data((refused + "\n").utf8)) }
    return e
}

/// H1 (#84): deli se cwd sam (root = cwd), zato ga shareCheck preveri, ko bi bil deljen; zavrnitev pove enkrat.
/// Preverjeno istovetnost hrani v checkedShareID (ShareClient.start: zamenjava mape med preverbo in start).
var checkedShareID: [UInt64]?
func cwdShareAllowed(_ cwd: String) -> Bool {
    let (id, why) = SharedFolders.shareCheck(cwd)
    checkedShareID = id
    guard let why else { return true }
    if refusedShares.insert(cwd).inserted { try? FileHandle.standardError.write(contentsOf: Data("minigw: not sharing \(cwd) (\(why))\n".utf8)) }
    return false
}

func shareCommand(_ a: [String]) -> Never {
    let sub = a.first ?? "list"
    // add: --work=direct|sync|native|native-direct|worktree|auto in --ro = privzeti način te mape in podmap (zastavica ob zagonu ima prednost)
    var work: String?, ro = false, rest: [String] = []
    for x in a.dropFirst() {
        if x.hasPrefix("--work=") { work = String(x.dropFirst(7)) } else if x == "--ro" { ro = true } else { rest.append(x) }
    }
    if let work, !SharedFolders.modes.contains(work) { fail("unknown --work=\(work) (use direct, sync, native, native-direct, worktree or auto)") }
    if let work, work.hasPrefix("native"), ro { fail("--work=\(work) cannot be read-only (the agent works in the gateway's own folder)") }
    let dir = URL(fileURLWithPath: rest.first ?? FileManager.default.currentDirectoryPath).standardizedFileURL.path
    guard SharedFolders.validPath(dir) else { fail("folder names with tabs or line breaks cannot be shared") }
    var list = sharedFolders()
    func save() {
        try? FileManager.default.createDirectory(at: sharedFoldersFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        guard (try? SharedFolders.format(list).write(to: sharedFoldersFile, atomically: true, encoding: .utf8)) != nil
        else { fail("cannot save \(sharedFoldersFile.path)") }
    }
    func describe(_ e: SharedFolders.Entry) -> String {
        e.path + (e.work.map { "  (\($0)" + (e.readOnly ? ", read-only)" : ")") } ?? (e.readOnly ? "  (read-only)" : ""))
    }
    switch sub {
    case "add":
        var isDir: ObjCBool = false
        guard FileManager.default.fileExists(atPath: dir, isDirectory: &isDir), isDir.boolValue else { fail("not a folder: \(dir)") }
        if let why = SharedFolders.shareRefusal(dir) { fail("refusing to share \(dir) (\(why)); share a project folder") }
        let e = SharedFolders.Entry(path: dir, work: work, readOnly: ro)
        let updated = SharedFolders.adding(e, to: list)
        if updated == list { print("already shared: \(describe(e))"); exit(0) }
        list = updated; save()
        print("shared with the gateway from now on: \(describe(e)) (and its subfolders)")
    case "remove":
        guard let kept = SharedFolders.removing(dir, from: list) else { fail("not shared: \(dir)") }
        list = kept; save()
        print("no longer shared: \(dir)")
    case "list":
        if list.isEmpty { print("no extra shared folders (folders under your home folder are shared by default)") }
        for e in list {
            print(describe(e) + (SharedFolders.shareRefusal(e.path).map { "  not shared: \($0) (minigw share remove \"\(e.path)\")" } ?? ""))
        }
    default:
        fail("usage: minigw share add [--work=direct|sync|native|native-direct|worktree|auto] [--ro] [folder] | minigw share remove [folder] | minigw share list")
    }
    exit(0)
}

/// stdin za claude: pod Claude Code ga minigw prebere v celoti in preveri (N6, N7), nato claude dobi iste bajte (nil = stdin).
var claudeStdin: Data?

/// L1: claude, ki ga minigw preveri (različica) in zažene, je ista datoteka; nil = ni absolutne poti (execvp kot prej,
/// »@« na stdin pa zavrnjen).
let claudeExe = Profiles.executable("claude", path: ProcessInfo.processInfo.environment["PATH"] ?? "")

/// Zažene claude (claudeExe ali kot prej po PATH); vrne se le ob napaki.
func execClaude(_ argv: [UnsafeMutablePointer<CChar>?]) {
    if let claudeExe { execv(claudeExe, argv) } else { execvp("claude", argv) }
}

/// H3: pod Claude Code le možnosti claude, ki ne dajo dovoljenj (Profiles.unsafeClaudeFlag); N6, N7: navodilo brez »@pot«
/// in »/ukaz« (Profiles.unsafePrompt), tudi na stdin. info: le podatki o claude (-v, -h), brez --settings (I1).
func refuseUnsafeClaudeFlags(info: Bool = false) {
    // #79: tudi claude med predniki, ne le CLAUDECODE; vsa varovala nato veljajo kot ob spremenljivki (claude je ne dobi, #7)
    if (ProcessInfo.processInfo.environment["CLAUDECODE"] ?? "").isEmpty, Profiles.claudeAncestor() { setenv("CLAUDECODE", "1", 1) }
    let env = ProcessInfo.processInfo.environment
    if let f = Profiles.unsafeClaudeFlag(args, env: env) {
        fail("\(f) is not accepted when minigw runs inside Claude Code: it could give the gateway's model permissions without asking you")
    }
    guard Profiles.checkClaudeArgs(env) else { return }
    var st = stat()
    if fstat(0, &st) == 0, st.st_mode & S_IFMT != S_IFCHR {  // terminal, /dev/null: ne bere
        let wait: Int32 = Profiles.promptWords(args).isEmpty ? 0 : 3000, read = Profiles.readStdin(fd: 0, waitMs: wait)
        if let n = Profiles.stdinNote(read: read, waitMs: wait, mode: st.st_mode) { try? FileHandle.standardError.write(contentsOf: Data((n + "\n").utf8)) }
        claudeStdin = read ?? Data()
    }
    let stdin = String(decoding: claudeStdin ?? Data(), as: UTF8.self)
    // #44: »@« na stdin le, ko ga gnezdeni claude zanesljivo ne bere (varovalo, --settings, različica); preveri le ob »@«
    let off = Profiles.stdinMentionsOff(stdin, info: info, guard: Profiles.promptGuard(args, env: env, stdinTerminal: isatty(0) == 1)) {
        claudeExe.flatMap { try? ClaudeCLI.validate($0).get() } ?? ""
    }
    if let r = Profiles.unsafePrompt(args, stdin: stdin, env: env, stdinMentionsOff: off) {
        fail(Profiles.promptRefusal(r))
    }
}

// MARK: ukazi

let minigwVersion = "0.11.4"  // bump-version.sh
var args = Array(CommandLine.arguments.dropFirst())
// --minigw-ro (ali MINIGW_SHARE=ro): mapa samo za branje; zastavica ne gre naprej v claude.
var readOnly = args.contains("--minigw-ro") || ProcessInfo.processInfo.environment["MINIGW_SHARE"] == "ro"
args.removeAll { $0 == "--minigw-ro" }
// --minigw-tools=none|read|edit (#119): orodja modela ponudnika; pod Claude Code dovoljeno, ker orodja le jemlje.
let toolsArg = Profiles.takeTools(args)
if let e = toolsArg.error { fail(e) }
args = toolsArg.rest
let toolsFlag = toolsArg.value
var toolsPlan: (tools: String?, error: String?) = (nil, nil)
// --minigw-role <ime> (ali MINIGW_ROLE): vloga klicatelja za zgodovino sej (kasneje omejitve); varovalo, ne meja.
let roleArg = GatewayHistory.takeRole(args, env: ProcessInfo.processInfo.environment["MINIGW_ROLE"])
let role = roleArg.role
args = roleArg.rest
if !roleArg.ok { fail("--minigw-role: 1-32 letters, digits, . _ or -") }
let reasoningArg = Profiles.takeReasoning(args, env: ProcessInfo.processInfo.environment["MINIGW_REASONING"])
let reasoning = reasoningArg.value
args = reasoningArg.rest
if !reasoningArg.ok { fail("--minigw-reasoning: expected off or default") }
// --minigw-phase/-activity/-task (ali MINIGW_PHASE/...): oznake za poročila o porabi; teka nikoli ne zavrnejo.
var runLabels: RunLabels
do {
    let taken = RunLabels.take(args, env: ProcessInfo.processInfo.environment, warn: { try? err.write(contentsOf: Data(("minigw: " + $0 + "\n").utf8)) })
    runLabels = taken.labels; args = taken.rest
}
// --minigw-work=sync (ali MINIGW_WORK=sync): agenti delajo v kopiji na routerju namesto v priklopu; privzeto auto.
// native: mapa je prek SMB mapa routerja → agenti delajo neposredno v njej (glej Native).
// Prednost: --minigw-work= / MINIGW_WORK > način mape iz »minigw share add --work=…« > auto.
var workFlag = ProcessInfo.processInfo.environment["MINIGW_WORK"].flatMap { $0.isEmpty ? nil : $0 }
var flagWork: String?  // N8: le iz argumentov (MINIGW_WORK v okolju Claude Code vpraša)
for a in args where a.hasPrefix("--minigw-work=") { workFlag = String(a.dropFirst("--minigw-work=".count)); flagWork = workFlag }
args.removeAll { $0.hasPrefix("--minigw-work=") }
if let w = workFlag, !SharedFolders.modes.contains(w) { fail("unknown --minigw-work=\(w) (use direct, sync, native, native-direct, worktree or auto)") }
// --minigw-profile <ime> (ali =ime): cel ukaz le s tem prehodom (#17).
while let i = args.firstIndex(where: { $0 == "--minigw-profile" || $0.hasPrefix("--minigw-profile=") }) {
    if args[i] == "--minigw-profile" {
        guard i + 1 < args.count else { fail("--minigw-profile needs a profile name") }
        profileFlag = args[i + 1]; args.removeSubrange(i...i + 1)
    } else { profileFlag = String(args[i].dropFirst("--minigw-profile=".count)); args.remove(at: i) }
}

// MINIGW_PROFILE=<ime>: okoljska oblika --minigw-profile (zastavica prevlada; model@profil prevlada okolje).
var profileFromEnv = false
if profileFlag == nil, agentConn() == nil, let v = ProcessInfo.processInfo.environment["MINIGW_PROFILE"], !v.isEmpty { profileFlag = v; profileFromEnv = true }

if agentConn() != nil, let first = args.first, ["connect", "reconnect", "disconnect", "profiles", "plugin", "uninstall"].contains(first) {
    fail("minigw runs inside an agent of the gateway (MINIGW_AGENT_URL): \(first) is not available here")
}
if let c = agentConn(), args.first?.hasPrefix("-") == true, args.contains("-p") || args.contains("--print") { agentAsk(c, args, tools: toolsFlag, reasoning: reasoning) }

switch args.first {
case "share":
    shareCommand(Array(args.dropFirst()))
case "project", "team", "kb", "note", "usage", "running":
    projectCommand(args[0], Array(args.dropFirst()))
case "plugin":
    pluginCommand(Array(args.dropFirst()))
case "uninstall":
    uninstallCommand(Array(args.dropFirst()))
case "gw", "router":  // router: starejše ime, skrit alias
    routerCommand(Array(args.dropFirst()))
    exit(0)
case "run":
    var argv = Array(args.dropFirst())
    if argv.first == "--" { argv.removeFirst() }
    guard !argv.isEmpty else { fail("usage: minigw run [--] <command> [args …]") }
    let c = route(requireProfile())
    let (proof, why) = nativeProof(c, FileManager.default.currentDirectoryPath)
    guard let proof else { fail("cannot run on the gateway: \(why)") }
    exit(runRemote(c, argv, proof))
case "connect":
    guard args.count >= 2 else { fail("usage: minigw connect <host[:port]> [--name <profile>] [--token <token> | --token -]   (- reads it from stdin)") }
    let names = profileNames()
    var name = defaultName(names)  // brez --name: zamenja privzeti profil (kot prej edino povezavo)
    if let i = args.firstIndex(of: "--name"), i + 1 < args.count { name = args[i + 1] }
    guard Profiles.valid(name) else { fail("invalid --name \(name) (lowercase letters, digits and -, up to 32)") }
    let saved = loadProfile(name)
    var token = saved.map { $0.token + ($0.key.map { "#" + $0 } ?? "") } ?? ""
    if let i = args.firstIndex(of: "--token"), i + 1 < args.count { token = args[i + 1] }
    if token == "-" { token = readKey("gateway token") }  // F3: s stdin ali brez odmeva, ne v argv
    guard !token.isEmpty else { fail("missing --token (copy it from Mini Gateway → Settings → General → Copy Token)") }
    let parts = token.split(separator: "#", maxSplits: 1, omittingEmptySubsequences: false).map(String.init)
    guard parts[0].count > 0, parts.count == 1 || parts[1].count > 0 else {  // #11: »#«, »#kljuc« ali »zeton#« ni žeton
        fail("the token is empty or incomplete: copy it again (Mini Gateway → Settings → General → Copy Token)")
    }
    let c = Connection(url: normalize(args[1]), token: parts[0], key: parts.count > 1 ? parts[1] : nil,
                       device: clientDevice())  // en ključ za vse profile
    let asProfile = name != Profiles.defaultName || names.contains { $0 != Profiles.defaultName } ? " as profile \(name)" : ""
    let (status, body) = get(route(Profile(name: name, conn: c)), "/v1/models")
    switch status {
    case 200: saveProfile(name, c); say("Connected to \(c.url)" + (c.isLocal && c.key == nil ? "" : " (encrypted)") + asProfile)
    case 401: fail("gateway at \(c.url) rejected the token")
    case 403:  // naprava še ni dovoljena (minigw serve): ključ naprave ostane, da ga prehod lahko doda
        saveProfile(name, c)
        let msg = (body?["error"] as? [String: Any])?["message"] as? String ?? ""
        fail("gateway at \(c.url) refused this device: \(oneLine(msg))\nthe profile is saved: after the device is approved on the gateway, run the same minigw connect again to finish")
    case 426: fail("gateway at \(c.url) needs an encrypted connection: copy the token again (it includes the gateway key)")
    case 0: fail(c.isLocal ? "cannot reach \(c.url)" : "cannot reach \(c.url), or the gateway key does not match (copy the token again)")
    default: fail("gateway at \(c.url) answered HTTP \(status)")
    }
    exit(0)

case "reconnect":
    reconnectCommand(Array(args.dropFirst()))

case "disconnect":
    let names = profileNames()  // le atributi: SecItemDelete ne potrebuje branja profila
    if names.isEmpty { _ = requireProfile() }
    if let f = profileFlag, !names.contains(f) { fail("no profile \(f) (minigw profiles lists them)") }
    var name = profileFlag ?? defaultName(names)
    if let i = args.firstIndex(of: "--name"), i + 1 < args.count { name = args[i + 1] }
    guard Profiles.valid(name), names.contains(name) else { fail("no profile \(name)") }
    SecItemDelete(keychainQuery(name) as CFDictionary)
    say(profileNames().isEmpty && name == Profiles.defaultName ? "Disconnected" : "Disconnected profile \(name)")
    exit(0)

case "profiles":
    let names = profileNames()
    switch Array(args.dropFirst()) {
    case [], ["list"]:
        guard !names.isEmpty else { fail("no profiles; run: minigw connect <host[:port]> --name <name> --token -") }
        let def = defaultName(names)
        for n in names { say((n == def ? "* " : "  ") + n + "  " + (loadProfile(n, skip: true)?.url ?? "?")) }
    case let a where a.count == 2 && a[0] == "default":
        guard names.contains(a[1]) else { fail("no profile \(a[1])") }
        try? FileManager.default.createDirectory(at: defaultProfileFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        guard (try? (a[1] + "\n").write(to: defaultProfileFile, atomically: true, encoding: .utf8)) != nil else { fail("cannot save \(defaultProfileFile.path)") }
        say("Default profile: \(a[1]) (its models also appear without @\(a[1]))")
    default: fail("usage: minigw profiles [list] | minigw profiles default <name>")
    }
    exit(0)

case "status":
    let ps = loadProfiles(listing: true)
    if ps.isEmpty { _ = requireProfile() }
    var ok = true
    for (i, p) in ps.enumerated() {
        if ps.count > 1 {
            if i > 0 { say("") }
            say("Profile:   \(p.name)" + (i == 0 ? " (default: its models also appear without @\(p.name))" : ""))
        }
        if !profileStatus(p), i == 0 { ok = false }
    }
    say("Secrets:   macOS Keychain")  // where the tokens and the device key are kept (never a file), never a value; the line set is in client/testdata/status-lines.json
    exit(ok ? 0 : 1)

case "models":
    let ps = loadProfiles(listing: true)
    if ps.isEmpty { _ = requireProfile() }
    var data: [[String: Any]]
    if ps.count == 1 {
        let (s, models) = get(route(ps[0]), "/v1/models")
        guard s == 200, let d = models?["data"] as? [[String: Any]] else { fail(failureReason(s, models, ps[0].name)) }
        data = d
    } else {
        let lists = ps.map { p -> [[String: Any]]? in
            var l: [[String: Any]]?, why = ""
            switch routeResult(p) {
            case .success(let c): (l, why) = fetchModels(c, p.name)
            case .failure(let e): why = e.message
            }
            if l == nil { try? err.write(contentsOf: Data("minigw: gateway \(p.name) (\(p.conn.url)): \(why); its models are left out\n".utf8)) }
            return l
        }
        guard let m = Profiles.merge(lists, names: ps.map(\.name)) else { fail("no gateway can list models (minigw status)") }
        data = m
    }
    Profiles.modelLines(data).forEach(say)
    exit(0)

case "--minigw-help", "-h", "--help", "-v", "--version":
    if args.first == "-v" || args.first == "--version" { say("minigw \(minigwVersion)"); exit(0) } else {  // le minigw (gw status)
        say("""
        minigw connect <host[:port]> [--name P] [--token T|-]  save a gateway as profile P (Keychain; - = stdin)
        minigw reconnect [--name P] [--token T|-]  new token for profile P; address, gateway key and device stay
        minigw status | models | disconnect [--name P]   all profiles; models of other profiles end in @P; disconnect without --name removes the DEFAULT profile (the device key stays)
        minigw profiles [default P]                list profiles, or pick the default (its models also without @P)
        minigw --minigw-profile P …                 use only profile P for this command
        minigw share add|remove [folder] | list    share a system or hidden folder itself (contents are always shared)
        minigw share add --work=native|native-direct|worktree|sync|direct|auto [--ro] [folder]   default mode for that folder (flag/env wins)
        \(ProjectEnv.projectHelp)
        \(ProjectEnv.teamHelp)
        \(ProjectEnv.kbHelp)
        \(ProjectEnv.noteHelp)
        \(ProjectEnv.usageHelp)
        \(ProjectEnv.runningHelp)
        minigw gw status|devices|provider|claude|token …    change the Mini Gateway app on this Mac (minigw gw help)
        minigw plugin install|uninstall|status       the Claude Code plugin minigw@mini-gateway, using this minigw
        minigw uninstall [--purge] [--yes]          remove what minigw added here (--purge: also settings, profiles, device key)
        minigw --minigw-ro [claude args]           share the current folder read-only (or MINIGW_SHARE=ro)
        minigw --minigw-tools none|read|edit [claude args]  tools of a provider model (LiteLLM, OpenRouter, xAI): none, read = Read, Grep, Glob (--minigw-ro = read), or edit = read plus Edit and Write in this folder, no commands; allowed inside Claude Code
        minigw --minigw-reasoning off|default [claude args]  provider reasoning for this request (or MINIGW_REASONING)
        minigw --minigw-role NAME [claude args]    the caller's role for the gateway's session history (or MINIGW_ROLE)
        inside Claude Code minigw passes only -p, --model and other options that do not widen permissions (MINIGW_ALLOW_UNSAFE_FLAGS=1 = all)
        minigw --minigw-work=sync [claude args]    agents work in a synced copy on the gateway (or MINIGW_WORK=sync)
        minigw --minigw-work=native [claude args]  folder is the gateway's SMB share: agents work there; git repository: each on its own branch minigw/… (or MINIGW_WORK=native)
        minigw --minigw-work=native-direct [claude args]  as native, but agents change the folder itself, one writing agent at a time
        minigw --minigw-work=worktree [claude args]  git repository: agents work in a clone on the gateway, results come back as branches minigw/…
        minigw --minigw-work=auto [claude args]    gateway share → native, git repository → worktree, otherwise sync (--minigw-ro → direct)
        minigw run [--] <command> [args …]          run a build in this folder on the gateway (SMB share, allowed in its Settings)
        minigw [claude options …]                    run Claude Code through the gateway
        """)
    }
    guard args.first != "--minigw-help" else { exit(0) }
    refuseUnsafeClaudeFlags(info: true)
    // Le podatki o claude: brez routerja, seje in deljenja mape.
    let argv = (["claude"] + args).map { strdup($0) } + [nil]
    execClaude(argv)
    fail("cannot run claude: \(String(cString: strerror(errno)))", code: 127)

default:
    break
}

// MARK: Claude Code prek routerja

refuseUnsafeClaudeFlags()  // H3: pred deljenjem mape in sejo (CLAUDECODE še ni odstranjen)
let callerEnv = ProcessInfo.processInfo.environment  // N8, L-31: pred odstranitvijo CLAUDECODE (#7)
if let f = flagWork {
    let entry = savedShare(FileManager.default.currentDirectoryPath)
    if Profiles.unsafeWork(f, saved: entry?.work, readOnly: readOnly || entry?.readOnly == true, env: callerEnv) {
        fail("--minigw-work=\(f) is not accepted when minigw runs inside Claude Code: the agent would change your files without a branch "
            + "to review; put MINIGW_WORK=\(f) in front of the command instead, so Claude Code asks you first (or save it for this folder: "
            + "minigw share add --work=\(f))")
    }
}

if agentConn() == nil {  // --model …@profil: ves zagon s tem prehodom, kot --minigw-profile (#8)
    let mp = Profiles.modelProfile(args, names: profileNames())
    if let p = mp.profile {
        if let f = profileFlag, f != p, !profileFromEnv { fail("--model \(mp.model) and --minigw-profile \(f) name different gateways") }
        profileFlag = p; args = mp.args
    }
}
ProjectEnv.hintProfile = profileFlag ?? ""  // the commands a message suggests carry the profile of this run
var modelsList: [String: Any]?  // /v1/models of the default profile's gateway, fetched at most once, only when needed
func fetchModels(_ c: Connection) -> [String: Any]? {
    if modelsList == nil { let (st, l) = get(c, "/v1/models"); if st == 200 { modelsList = l } }
    return modelsList
}
do {  // #119: model brez pripone profila (modelProfile zgoraj); shranjena nastavitev mape samo za branje šteje kot --minigw-ro (SharedFolders.mode)
    let entry = savedShare(FileManager.default.currentDirectoryPath)
    toolsPlan = Profiles.toolsFor(model: Profiles.modelArg(args), flag: toolsFlag,
                                  readOnly: SharedFolders.mode(flag: workFlag, saved: entry, readOnly: readOnly).readOnly,
                                  listed: { m in  // only for a name that looks like an agent
                                      let ps = loadProfiles()
                                      return !ps.isEmpty && Profiles.providerListed(list: fetchModels(route(ps[0])), model: m)
                                  })
    if let e = toolsPlan.error { fail(e) }
    if toolsPlan.tools != nil, let f = Profiles.toolsWiden(args) {
        fail("\(f) is not accepted together with --minigw-tools (or --minigw-ro for a provider model): it could widen the tools of the model")
    }
}
let profiles = loadProfiles()
if profiles.isEmpty { _ = requireProfile() }
let saved = profiles[0].conn  // privzeti profil: mapa, glave in modeli brez pripone kot prej
do {  // 0.6.0: the project of this folder; the proxy sets it on every request and removes any other (not in ANTHROPIC_CUSTOM_HEADERS)
    let h = try Projects.headerFor(cwd: FileManager.default.currentDirectoryPath, gateway: Projects.gatewayID(url: saved.url, key: saved.key),
                                   statePath: Projects.statePath(), agent: agentConn() != nil)
    proxyProject = h.replacingOccurrences(of: "x-minigw-project: ", with: "")
} catch { fail((error as? ProjectError)?.message ?? "\(error)") }
let c = route(profiles[0])
if toolsPlan.tools == "edit" {  // the gateway's owner sets the highest level per model (minigw gw provider tools); the gateway checks it again per request
    if let msg = Profiles.editRefusal(list: fetchModels(c), model: Profiles.modelArg(args)) { fail(msg) }
}
proxyProject = ""  // only the default profile's gateway knows this project id; other profiles' proxies never send it
let promptGuard = Profiles.promptGuard(args, env: ProcessInfo.processInfo.environment, stdinTerminal: isatty(0) == 1)  // pred #7 (CLAUDECODE)
let mentionSettings = promptGuard && Profiles.checkClaudeArgs(ProcessInfo.processInfo.environment)  // I17, pred #7
for (k, v) in ProcessInfo.processInfo.environment where Profiles.parentClaudeVar(k, value: v) { unsetenv(k) }  // #7
if promptGuard { setenv("CLAUDE_CODE_DISABLE_FILE_MENTIONS", "1", 1) }  // N6b
setenv("ANTHROPIC_BASE_URL", c.url, 1)
setenv("ANTHROPIC_AUTH_TOKEN", c.token, 1)
setenv("ENABLE_CLAUDEAI_MCP_SERVERS", "false", 0)  // prijava s prehodom: povezav claude.ai tako ni, brez opozorila claude ob vsakem zagonu (kot Go)
setenv("ANTHROPIC_API_KEY", "", 1)
setenv("CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY", "1", 1)
setenv("API_TIMEOUT_MS", "1800000", 1)
setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1", 1)

// #79: -c/--continue = zadnji pogovor minigw v tej mapi (--resume <id>), ne zadnji pogovor claude v ~/.claude
let lastSessionFile = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
    .appendingPathComponent("minigw/last-session.json")
if let f = Profiles.combinedSessionFlag(args) {
    fail("\(f): write -c and -r as separate options (for example -p -c), so that minigw can pass the right conversation")
}
let continued = Profiles.continueSession(args, last: Profiles.lastSession(file: lastSessionFile, cwd: FileManager.default.currentDirectoryPath))
args = continued.args
if continued.dropped {
    err.write(Data("minigw: no earlier minigw conversation in \(FileManager.default.currentDirectoryPath); starting a new one\n".utf8))
}
// Seja: router po njej loči seje claude -p in niti Siri. Obstoječa ob --resume <id>, sicer nova.
var sid = ""
var own = false
// #66: picker (--resume brez ID-ja), parent (ID ob --resume), fork (--fork-session), explicit (--session-id)
var picker = false, fork = false, explicit = false, parent = ""
for (i, a) in args.enumerated() {
    if a == "--" { break }  // po »--« so le argumenti
    switch a {
    case "-r", "--resume":  // brez ID-ja = izbirnik sej v claude; nikoli skupaj z --session-id
        own = true
        if i + 1 < args.count, !args[i + 1].hasPrefix("-") { sid = args[i + 1]; parent = sid } else { picker = true }
    case let a where a.hasPrefix("--resume="): own = true; sid = String(a.dropFirst("--resume=".count)); parent = sid
    case "--session-id": if i + 1 < args.count { sid = args[i + 1] }; own = true; explicit = true
    case "--fork-session": fork = true
    default: break
    }
}
if fork, !parent.isEmpty, !explicit { sid = "" }  // L2: razcepljen pogovor je na prehodu nova seja (svoja veja), ne seja starša
if sid.isEmpty {
    sid = UUID().uuidString.lowercased()  // tudi ob izbirniku: router po njem deli mapo
    if !own { args = ["--session-id", sid] + args }
}
// Zapis le zunaj Claude Code (skilli ne prepišejo pogovora uporabnika) in ko je ID seje claude znan (izbirnik in razcep
// ga izbereta sama); po uspešnem teku claude (zato tedaj brez exec).
let recordSession = (callerEnv["CLAUDECODE"] ?? "").isEmpty && !picker && (!fork || parent.isEmpty || explicit)

if promptGuard { args = ["--disable-slash-commands"] + args }  // N7
// I17: env v --settings premaga env v uporabnikovem settings.json (izmerjeno, 2.1.318)
if mentionSettings { args = ["--settings", Profiles.mentionSettings] + args }
if let tools = toolsPlan.tools {  // #119: za zavrnjenim --tools (refuseUnsafeClaudeFlags) in promptGuard
    args = Profiles.toolsArgs(tools, args: args) + args
    try? err.write(contentsOf: Data((Profiles.toolsLine(tools) + "\n").utf8))
}
for (k, v) in Profiles.helperModelEnv(args, env: callerEnv) { setenv(k, v, 1) }  // #78, po #7
args = Profiles.finalAnswerArgs(args)  // #78: the whole answer in the final message
let streamArgs = Profiles.streamArgs(args), streamed = streamArgs != nil  // #78: minigw izpiše vsa besedila modela
if let streamArgs { args = streamArgs }
held.withLock { $0.on = streamed }
let argv = (["claude"] + args).map { strdup($0) } + [nil]
let cwd = FileManager.default.currentDirectoryPath
let routerHost = URLComponents(string: saved.url)?.host ?? ""
// Mapo deli le z oddaljenim routerjem (pravilo v autoShare, enako kot odjemalec Go); MINIGW_SHARE=0/1 preglasi.
let shareEnv = ProcessInfo.processInfo.environment["MINIGW_SHARE"]
let remoteRouter = !["127.0.0.1", "localhost", "::1"].contains(routerHost)
let wantShare = (shareEnv == "1"
    || (shareEnv != "0" && remoteRouter
        && (SharedFolders.autoShare(cwd) || savedShare(cwd) != nil))) && cwdShareAllowed(cwd)  // H1 (#84), tudi MINIGW_SHARE=1
let mode = SharedFolders.mode(flag: workFlag, saved: savedShare(cwd), readOnly: readOnly)
if let asked = workFlag ?? savedShare(cwd)?.work, asked.hasPrefix("native") || asked == "worktree", mode.work != asked {
    try? err.write(contentsOf: Data("minigw: \(asked) mode cannot be read-only; sharing the folder read-only instead\n".utf8))
}
let work = mode.work
readOnly = mode.readOnly
// direct ni izbran izrecno (privzeto, auto ali samo za branje namesto worktree/native): prehod brez priklopa → sync
let askedWork = workFlag ?? savedShare(cwd)?.work
let implicitWork = SharedFolders.implicitWork(asked: askedWork, work: work)

// x-claude-mini-share: router po ponovnem zagonu počaka, da se mapa znova registrira (namesto napake cwd_unavailable).
setenv("ANTHROPIC_CUSTOM_HEADERS", "x-claude-mini-session: \(sid)\nx-claude-mini-cwd: \(cwd)" + (wantShare ? "\nx-claude-mini-share: 1" : "")
       + (role.isEmpty ? "" : "\nx-claude-mini-role: \(role)")
       + (reasoning.isEmpty ? "" : "\nx-claude-mini-reasoning: \(reasoning)")
       + { runLabels.withBranch(cwd: cwd, linkRoot: { RunLabels.linkRoot($0, statePath: Projects.statePath()) }, branch: { RunLabels.gitBranch($0, root: $1) }); return runLabels.headers }()
       + (readOnly ? "\nx-claude-mini-ro: 1" : "")
       + (toolsPlan.tools.map { "\nx-claude-mini-tools: " + $0 } ?? ""), 1)  // the level of this run: the gateway refuses one above its cap for the model  // --minigw-ro velja tudi brez deljenja (prehod na tem Macu)

// Brez proxyja in brez mape: minigw ni več potreben → exec (razen s prebranim stdin: tega claude dobi po cevi).
guard streamed || claudeStdin != nil || !proxies.isEmpty || (wantShare && !sid.isEmpty) || profiles.count > 1 || recordSession else {
    execClaude(argv)
    fail("cannot run claude: \(String(cString: strerror(errno))) (is Claude Code installed and in PATH?)", code: 127)
}

if !wantShare && remoteRouter && shareEnv != "0" {
    try? err.write(contentsOf: Data("minigw: \(cwd) is not shared with the gateway, so agent models (Codex, Claude CLI, Grok) cannot see it; to share it run: minigw share add\n".utf8))
}
// Načini po vrsti (auto: native → worktree → sync); naslednji, če router prejšnjega ne sprejme.
// auto: worktree le v korenu repozitorija; izrecni worktree tudi v nadrejenem.
let top = ["auto", "worktree"].contains(work) ? Worktree.toplevel(cwd).flatMap { work == "auto" && !SharedFolders.repoRoot($0, cwd) ? nil : $0 } : nil
let smb = work == "auto" && Native.detect(cwd: cwd, override: ProcessInfo.processInfo.environment["MINIGW_NATIVE_MOUNT"]) != nil
var tries = SharedFolders.candidates(work: work, readOnly: readOnly, smb: smb, git: top != nil)
// Brez commita ni posnetka: enkrat preveri, nato sync (#10).
let noSnapshot = top.flatMap { tries.contains("worktree") ? Worktree.snapshotBlocker(top: $0) : nil }
if noSnapshot != nil { tries.removeAll { $0 == "worktree" } }
tries = Profiles.noDirectFallback(tries, flag: flagWork, saved: savedShare(cwd)?.work, readOnly: readOnly, env: callerEnv)
if tries.isEmpty {
    fail("--minigw-work=\(flagWork ?? "") is not possible in \(cwd), and inside Claude Code minigw does not fall back to direct "
        + "(the agent would change your files without a branch to review); put MINIGW_WORK=direct in front of the command instead")
}
/// #66: ključ pogovora (enak za vse prehode).
let convKey = Worktree.conversation(session: sid, parent: parent, picker: picker, fork: fork)
@Sendable func conversation(_ top: String?) -> Worktree.Conv { top == nil ? Worktree.Conv() : convKey }

var share = ShareClient(c, session: sid, root: URL(fileURLWithPath: cwd), readOnly: readOnly, kind: "direct")
var registered = false
if wantShare, !sid.isEmpty {
    if work == "worktree", top == nil { try? err.write(contentsOf: Data("minigw: \(cwd) is not in a git repository; worktree mode is not possible\n".utf8)) }
    if let noSnapshot { try? err.write(contentsOf: Data("minigw: \(noSnapshot); using \(tries[0])\n".utf8)) }
    (share, registered) = registerShare(c, tries: tries, quiet: false)
}
let capped = share.capped  // pred start: ponovna registracija ga lahko prepiše
if !wantShare || sid.isEmpty {
    // le šifrirani proxy
} else if registered {
    if share.worktree { share.conv = conversation(share.top); share.gateway = saved.url }
    share.start(checked: checkedShareID)
    if share.native && share.branches {
        try? err.write(contentsOf: Data("minigw: \(cwd) is a folder of \(routerHost) (SMB): agent models work there in clones of this git repository, each on its own branch minigw/… (native; --minigw-work=native-direct = in the folder itself)\n".utf8))
    } else if share.native {
        try? err.write(contentsOf: Data("minigw: \(cwd) is a folder of \(routerHost) (SMB): agent models work in it there directly\(share.locked ? ", one writing agent at a time" : "")\(SharedFolders.cappedNative(capped)) (native)\n".utf8))
    } else if share.worktree {
        try? err.write(contentsOf: Data("minigw: agent models work in a clone of this git repository on \(routerHost); their work comes back as branch minigw/… (minigw prints the range to review; your uncommitted and untracked, not ignored files are sent too; worktree)\n".utf8))
    } else {
        try? err.write(contentsOf: Data("minigw: \(share.sync ? "syncing" : "sharing") \(cwd) \(readOnly ? "read-only" : SharedFolders.cappedMode(capped)) with \(routerHost) for agent models (--minigw-ro = read-only, MINIGW_SHARE=0 = off)\n".utf8))
    }
} else {
    let why = "gateway did not accept the folder" + (share.refusal.isEmpty ? "" : ": " + oneLine(share.refusal))
    try? err.write(contentsOf: Data("minigw: \(why); Claude CLI models with tools will not see it\n".utf8))
}

/// Načini po vrsti (auto: native → worktree → sync); naslednji, če prehod prejšnjega ne sprejme.
/// direct ni izbran izrecno (ni načina, auto ali samo za branje namesto worktree/native): prehod brez priklopa mape (minigw serve na Windows, Linux) direct
/// zavrne → kot auto: worktree v repozitoriju git s commitom, sicer sync. Izrecni direct ostane napaka.
@Sendable func registerShare(_ c: Connection, tries: [String], quiet: Bool, top: String? = top, implicit: Bool = implicitWork) -> (ShareClient, Bool) {
    var sc = ShareClient(c, session: sid, root: URL(fileURLWithPath: cwd), readOnly: readOnly, kind: "direct")
    for (i, w) in tries.enumerated() {
        sc = ShareClient(c, session: sid, root: URL(fileURLWithPath: cwd), readOnly: readOnly, kind: w, top: top)
        if sc.register() { return (sc, true) }
        if i + 1 < tries.count, !quiet { try? err.write(contentsOf: Data("minigw: \(w) mode not available: \(sc.refusal); trying \(tries[i + 1])\n".utf8)) }
    }
    guard implicit, sc.refusal.hasPrefix("this gateway supports --minigw-work=") else { return (sc, false) }
    let t = Worktree.toplevel(cwd)
    let why = !readOnly && SharedFolders.repoRoot(t, cwd) ? t.map { Worktree.snapshotBlocker(top: $0) ?? "" } : nil
    if let why, !why.isEmpty, !quiet { try? err.write(contentsOf: Data("minigw: \(why)\n".utf8)) }
    let auto = why == "" ? ["worktree", "sync"] : ["sync"]
    if !quiet { try? err.write(contentsOf: Data("minigw: the gateway has no folder mount; using \(auto[0]) mode (--minigw-work= to choose)\n".utf8)) }
    return registerShare(c, tries: auto, quiet: quiet, top: t, implicit: false)
}

// Več profilov: lokalni usmerjevalnik pred Claude Code; mapa pri drugem prehodu ob prvi zahtevi zanj (#17).
final class Extras: @unchecked Sendable {
    private let lock = NSLock()
    private var list: [ShareClient] = []
    func add(_ s: ShareClient) { lock.withLock { list.append(s) } }
    func unregister() { lock.withLock { list }.forEach { $0.unregister() } }
}
let extras = Extras()
var mux: ProfileMux?
if profiles.count > 1 {
    var targets = [ProfileMux.Target(name: profiles[0].name, url: c.url, token: c.token)]
    var hooks: [String: @Sendable () -> Bool] = [:]
    let tries = tries
    for p in profiles.dropFirst() {
        let rc: Connection
        switch routeResult(p) {
        case .success(let r): rc = r
        case .failure(let e): try? err.write(contentsOf: Data("minigw: \(e.message); its models are left out\n".utf8)); continue
        }
        targets.append(ProfileMux.Target(name: p.name, url: rc.url, token: rc.token))
        let remote = !p.conn.isLocal
        let want = (shareEnv == "1" || (shareEnv != "0" && remote && (SharedFolders.autoShare(cwd) || savedShare(cwd) != nil))) && cwdShareAllowed(cwd)
        guard want, !sid.isEmpty else { continue }
        let name = p.name, gw = p.conn.url
        hooks[name] = {
            let (sc, ok) = registerShare(rc, tries: tries, quiet: true)
            guard ok else { try? err.write(contentsOf: Data("minigw: gateway \(name) did not accept the folder: \(sc.refusal)\n".utf8)); return false }
            if sc.worktree { sc.conv = conversation(sc.top); sc.gateway = gw }
            sc.start(checked: checkedShareID); extras.add(sc)
            return true
        }
    }
    if targets.count > 1 {
        let m = ProfileMux(targets: targets, share: hooks)
        do { try m.start() } catch { fail("cannot start minigw's local proxy: \(error)") }
        mux = m
        setenv("ANTHROPIC_BASE_URL", m.localURL, 1)
        setenv("ANTHROPIC_AUTH_TOKEN", m.secret, 1)
        try? err.write(contentsOf: Data("minigw: \(targets.count) gateways; models of \(profiles[0].name) also without a suffix, the others as <model>@<profile> (minigw models)\n".utf8))
    }
}

// claude kot podproces (minigw mora ostati za share); Ctrl+C dobi claude.
signal(SIGINT, SIG_IGN)
signal(SIGQUIT, SIG_IGN)
var attr: posix_spawnattr_t?
posix_spawnattr_init(&attr)
var defaults = sigset_t()
sigemptyset(&defaults); sigaddset(&defaults, SIGINT); sigaddset(&defaults, SIGQUIT); sigaddset(&defaults, SIGPIPE)
sigaddset(&defaults, SIGTERM); sigaddset(&defaults, SIGHUP)
posix_spawnattr_setsigdefault(&attr, &defaults)
posix_spawnattr_setflags(&attr, Int16(POSIX_SPAWN_SETSIGDEF))
var actions: posix_spawn_file_actions_t?
posix_spawn_file_actions_init(&actions)
var stdinPipe: [Int32] = [-1, -1]
if claudeStdin != nil {  // prebrani stdin gre claude po cevi
    guard pipe(&stdinPipe) == 0 else { fail("cannot pass stdin to claude: \(String(cString: strerror(errno)))") }
    posix_spawn_file_actions_adddup2(&actions, stdinPipe[0], 0)
    posix_spawn_file_actions_addclose(&actions, stdinPipe[0])
    posix_spawn_file_actions_addclose(&actions, stdinPipe[1])
}
var outPipe: [Int32] = [-1, -1]
if streamed {  // #78: stdout claude (stream-json) bere minigw
    guard pipe(&outPipe) == 0 else { fail("cannot run claude: \(String(cString: strerror(errno)))") }
    posix_spawn_file_actions_adddup2(&actions, outPipe[1], 1)
    posix_spawn_file_actions_addclose(&actions, outPipe[0])
    posix_spawn_file_actions_addclose(&actions, outPipe[1])
}
var pid: pid_t = 0
let rc = claudeExe.map { posix_spawn(&pid, $0, &actions, &attr, argv, environ) } ?? posix_spawnp(&pid, "claude", &actions, &attr, argv, environ)
guard rc == 0 else {
    share.unregister(); extras.unregister()
    fail("cannot run claude: \(String(cString: strerror(rc))) (is Claude Code installed and in PATH?)", code: 127)
}
if let data = claudeStdin {
    close(stdinPipe[0])
    signal(SIGPIPE, SIG_IGN)  // claude konča, preden prebere vse: EPIPE namesto konca minigw (claude dobi privzetega)
    let w = FileHandle(fileDescriptor: stdinPipe[1], closeOnDealloc: true)
    Thread.detachNewThread { try? w.write(contentsOf: data); try? w.close() }
}
// #78: kill minigw ne pusti claude brez starša: SIGTERM in SIGHUP gresta claude, minigw počaka nanj in pospravi.
let forwarded = [SIGTERM, SIGHUP].map { sig in
    signal(sig, SIG_IGN)
    let src = DispatchSource.makeSignalSource(signal: sig, queue: .global())
    src.setEventHandler { kill(pid, sig) }
    src.resume()
    return src
}
var printer = Profiles.StreamText(), streamBroken = false, outputDropped = false
var status: Int32 = 0, exited = false
if streamed {
    signal(SIGPIPE, SIG_IGN)  // L2: | head → EPIPE, vrstice o vejah gredo še na stderr (claude dobi privzetega: setsigdefault)
    close(outPipe[1])
    var buf = Data(), chunk = [UInt8](repeating: 0, count: 64 << 10), deadline = Date.distantFuture
    let gate = Profiles.OutputGate(out: out, err: err)  // #80: stdout brez bralca ne ustavi branja in roka
    func show(_ line: Data) {
        let (o, e) = printer.line(line)
        gate.out(o)
        gate.err(e)
    }
    // vnuk, ki drži stdout, ne zadrži minigw: po koncu claude še največ 2 s branja
    reading: while !printer.done, Date() < deadline {
        var p = pollfd(fd: outPipe[0], events: Int16(POLLIN), revents: 0)
        if poll(&p, 1, 200) > 0 {
            let n = read(outPipe[0], &chunk, chunk.count)
            if n == 0 || (n < 0 && errno != EINTR && errno != EAGAIN) { break }
            if n > 0 { buf.append(contentsOf: chunk[..<n]) }
            while let i = buf.firstIndex(of: 0x0A) {
                show(buf[buf.startIndex..<i])
                buf.removeSubrange(buf.startIndex...i)
                if printer.done { break reading }
            }
            if buf.count > Profiles.StreamText.lineMax {
                gate.err("minigw: cannot read claude's output: line longer than \(Profiles.StreamText.lineMax >> 20) MB\n")
                streamBroken = true
                break
            }
        }
        if !exited, waitpid(pid, &status, WNOHANG) == pid { exited = true; deadline = Date() + 2 }
    }
    if !printer.done, !streamBroken { show(buf) }
    let (o, e) = printer.end()
    gate.out(o)
    gate.err(e)
    if let w = printer.warning { gate.err(w) }
    gate.close(timeout: exited ? deadline.timeIntervalSinceNow : 2)  // kot Go: največ 2 s po koncu claude, nato vrstice o vejah
    if gate.dropped {
        outputDropped = true
        try? err.write(contentsOf: Data("minigw: output dropped: nobody read stdout (over 16 MB waiting)\n".utf8))
    }
    close(outPipe[0])  // claude ob nadaljnjem pisanju dobi EPIPE/SIGPIPE, ne obvisi
}
// L-b: claude se ustavi sam (Ctrl+Z: SIGSTOP sebi, terminal je v načinu raw): minigw se ustavi za njim, da lupina dobi
// terminal nazaj; po fg (SIGCONT skupini) še claude dobi SIGCONT.
while !exited {
    if waitpid(pid, &status, WUNTRACED) == -1 {
        if errno == EINTR { continue }
        break
    }
    if status & 0x7f == 0x7f {  // WIFSTOPPED
        kill(getpid(), SIGSTOP)
        kill(pid, SIGCONT)
        continue
    }
    exited = true
}
releaseHeld()
forwarded.forEach { $0.cancel() }
share.unregister()
extras.unregister()
let killedBy = status & 0x7f  // WTERMSIG (0 = izhod)
let code = killedBy == 0 ? (status >> 8) & 0xff : 128 + killedBy
if code == 0, recordSession { Profiles.saveLastSession(file: lastSessionFile, cwd: FileManager.default.currentDirectoryPath, sid: sid) }
if killedBy != 0 {  // L-b: minigw konča z istim signalom kot claude (lupina vidi signal, ne 128+n)
    signal(killedBy, SIG_DFL)
    kill(getpid(), killedBy)
}
exit(code == 0 && (printer.failed || streamBroken || outputDropped) ? 1 : code)
