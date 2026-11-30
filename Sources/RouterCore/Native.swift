import CryptoKit
import Foundation

/// minigw --minigw-work=native in `minigw run`: odjemalec dela v mapi, ki je prek SMB priklopljena mapa tega Maca.
/// Agent in ukazi tečejo neposredno v tej mapi (brez priklopa WebDAV ali kopije).
///
/// Zaznavanje (odjemalec ničesar ne dokaže s potjo):
/// 1. minigw iz priklopa (statfs, /proc/self/mountinfo, UNC) pošlje ime sheme SMB in relativno pot (`Java`, `projects`).
/// 2. Router ime preslika v svojo mapo (`sharing -l`); mapa mora ostati v shemi in biti v dovoljenih mapah (Settings).
/// 3. Router v mapo zapiše `.minigw-native-<id>` z naključno vsebino; minigw jo prebere skozi svoj priklop in jo vrne.
///    Le kdor vidi prav to mapo, pozna vsebino: enaka pot na drugem disku ali druga mapa ne zadošča.
/// Dokaz preveri pravilnost (ista mapa), ni dovoljenje: dovoljenje so žeton, naprava, shema in dovoljene mape.
/// Native ima pomen načina direct: agent spreminja vse datoteke mape (tudi .git, .claude/settings*.json); za zaščitene
/// poti je način sync.
public enum Native {
    /// Priklop SMB na odjemalcu → (shema, relativna pot pod njo). `source`: `//uporabnik@strežnik/Shema[/podmapa]`
    /// (macOS f_mntfromname, Linux cifs; odstotki dekodirani), `mountPoint`: kam je priklopljena, `cwd`: delovna mapa.
    public static func smbPath(source: String, mountPoint: String, cwd: String) -> (share: String, path: String)? {
        guard source.hasPrefix("//") else { return nil }
        let parts = source.dropFirst(2).split(separator: "/", omittingEmptySubsequences: true).map { $0.removingPercentEncoding ?? String($0) }
        guard parts.count >= 2 else { return nil }  // strežnik in shema
        let mp = mountPoint.hasSuffix("/") && mountPoint.count > 1 ? String(mountPoint.dropLast()) : mountPoint
        guard cwd == mp || cwd.hasPrefix(mp == "/" ? "/" : mp + "/") else { return nil }
        let rel = (Array(parts.dropFirst(2)) + cwd.dropFirst(mp.count).split(separator: "/").map(String.init)).joined(separator: "/")
        return (parts[1], rel)
    }

    /// Priklop SMB, na katerem je `cwd` (macOS statfs). `override`: MINIGW_NATIVE_MOUNT=`<shema>=<mapa>`, mapa na
    /// odjemalcu, ki je ta shema (zaznavanje ne uspe ali preizkus brez SMB); router vseeno preveri vsebino označbe.
    public static func detect(cwd: String, override: String? = nil) -> (share: String, path: String)? {
        if let o = override, let eq = o.firstIndex(of: "=") {
            return smbPath(source: "//minigw/" + o[..<eq], mountPoint: String(o[o.index(after: eq)...]), cwd: cwd)
        }
        var st = statfs()
        guard statfs(cwd, &st) == 0 else { return nil }
        func s<T>(_ v: T) -> String { withUnsafeBytes(of: v) { String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self) } }
        guard s(st.f_fstypename) == "smbfs" else { return nil }
        return smbPath(source: s(st.f_mntfromname), mountPoint: s(st.f_mntonname), cwd: cwd)
    }

    /// Ime označbe, ki jo odjemalec sme prebrati (router ni zaupanja vreden: nikoli druga datoteka).
    public static func validMarker(_ name: String) -> Bool { name.range(of: #"^\.minigw-native-[0-9a-f]{32}$"#, options: .regularExpression) != nil }

    /// Vsebina označbe skozi priklop odjemalca (navadna datoteka, ne povezava); nil, če je (še) ni.
    public static func readMarker(_ url: URL) -> String? {
        Sync.read(url, max: 128).map { String(decoding: $0, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines) }
    }

    /// Izhod `minigw run` za terminal: obdrži le barve (SGR, ESC[…m), \n \r \t \b; izpusti OSC, DCS, APC, PM, druge CSI in
    /// kontrolne znake (router ni zaupanja vreden: naslov okna, odložišče, poizvedbe terminala). Brez stanja med kosi:
    /// nedokončano zaporedje na koncu kosa izpade. Tudi C1 v UTF-8 (C2 80–C2 9F). ponytail: goli bajt 0x9B ostane
    /// (neveljaven UTF-8, terminali v UTF-8 ga ne izvajajo).
    public static func terminalSafe(_ d: Data) -> Data {
        let b = [UInt8](d)
        var out = Data(capacity: b.count), i = 0
        while i < b.count {
            let c = b[i]
            if c == 0x1B {
                guard i + 1 < b.count else { break }
                let k = b[i + 1]
                if k == UInt8(ascii: "[") {
                    var j = i + 2
                    while j < b.count, (0x30...0x3F).contains(b[j]) { j += 1 }
                    let params = b[(i + 2)..<j]
                    var inter = false
                    while j < b.count, (0x20...0x2F).contains(b[j]) { j += 1; inter = true }
                    guard j < b.count, (0x40...0x7E).contains(b[j]) else { break }  // nedokončano
                    if b[j] == UInt8(ascii: "m"), !inter, params.allSatisfy({ $0 == 0x3B || (0x30...0x39).contains($0) }) { out.append(contentsOf: b[i...j]) }
                    i = j + 1
                } else if [UInt8(ascii: "]"), UInt8(ascii: "P"), UInt8(ascii: "X"), UInt8(ascii: "^"), UInt8(ascii: "_")].contains(k) {
                    var j = i + 2  // niz do BEL ali ST (ESC \\)
                    while j < b.count, b[j] != 0x07, !(b[j] == 0x1B && j + 1 < b.count && b[j + 1] == UInt8(ascii: "\\")) { j += 1 }
                    i = j < b.count && b[j] == 0x1B ? j + 2 : j + 1
                } else {
                    i += 2
                }
            } else {
                if c == 0xC2, i + 1 == b.count { break }  // osamljen na koncu (glej TerminalFilter)
                if c == 0xC2, (0x80...0x9F).contains(b[i + 1]) { i += 2; continue }  // C1 v UTF-8 (U+0080–U+009F)
                if c >= 0x20 && c != 0x7F || [0x0A, 0x0D, 0x09, 0x08].contains(c) { out.append(c) }
                i += 1
            }
        }
        return out
    }

    /// terminalSafe za tok kosov: končni 0xC2 počaka na naslednji kos, zato C1 (C2 9B …) ne zdrsne čez mejo kosa,
    /// znak UTF-8, razdeljen drugje (C4 | 8D), pa ostane cel.
    public struct TerminalFilter {
        var held = Data()
        public init() {}
        public mutating func feed(_ d: Data) -> Data {
            var all = held + d
            held = all.last == 0xC2 ? Data([all.removeLast()]) : Data()
            return Native.terminalSafe(all)
        }
    }

    /// Sheme SMB tega Maca iz `sharing -l`: ime SMB → pot (le deljene, »shared: 1«, in ne samo za branje: agent piše).
    public static func smbShares(_ listing: String) -> [String: String] {
        var out: [String: String] = [:], path = "", inSMB = false, name = "", shared = false, readOnly = false
        for raw in listing.split(whereSeparator: \.isNewline) {
            let line = raw.trimmingCharacters(in: .whitespaces)
            func value() -> String { String(line.drop { $0 != ":" }.dropFirst()).trimmingCharacters(in: .whitespaces) }
            if line.hasPrefix("smb:") { inSMB = true; name = ""; shared = false; readOnly = false }
            else if line.hasPrefix("}") {
                if inSMB, shared, !readOnly, !name.isEmpty, !path.isEmpty { out[name] = path }
                inSMB = false
            }
            else if !inSMB, line.hasPrefix("path:") { path = value() }
            else if inSMB, line.hasPrefix("name:") { name = value() }
            else if inSMB, line.hasPrefix("shared:") { shared = value() == "1" }
            else if inSMB, line.hasPrefix("read-only:") { readOnly = value() != "0" }
        }
        return out
    }

    /// Sheme SMB tega Maca (ob vsaki zahtevi: shemo lahko uporabnik doda ali odstrani kadar koli).
    static func localShares() -> [String: String] {
        let p = Process(), pipe = Pipe()
        p.executableURL = URL(fileURLWithPath: "/usr/sbin/sharing")
        p.arguments = ["-l"]
        p.standardOutput = pipe
        p.standardError = FileHandle.nullDevice
        guard (try? p.run()) != nil else { return [:] }
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        let shares = smbShares(String(decoding: data, as: UTF8.self))
        // Napaka branja (ni nastavitev ali strežnik SMB ni vklopljen) = brez sheme domače mape.
        guard let prefs = NSDictionary(contentsOfFile: "/Library/Preferences/SystemConfiguration/com.apple.smb.server.plist"),
              smbdEnabled(run(["/bin/launchctl", "print-disabled", "system"])) else { return shares }
        return withHomeShare(shares, virtualHomes: prefs["VirtualHomeShares"] as? Bool)
    }

    /// Izpis `launchctl print-disabled system`: strežnik SMB vklopljen (File Sharing → SMB).
    public static func smbdEnabled(_ listing: String?) -> Bool {
        listing?.split(whereSeparator: \.isNewline).contains {
            let l = $0.trimmingCharacters(in: .whitespaces)
            return l == "\"com.apple.smbd\" => enabled" || l == "\"com.apple.smbd\" => false"
        } ?? false
    }

    private static func run(_ argv: [String]) -> String? {
        let p = Process(), pipe = Pipe()
        p.executableURL = URL(fileURLWithPath: argv[0])
        p.arguments = Array(argv.dropFirst())
        p.standardOutput = pipe
        p.standardError = FileHandle.nullDevice
        guard (try? p.run()) != nil else { return nil }
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        return p.terminationStatus == 0 ? String(decoding: data, as: UTF8.self) : nil
    }

    /// Kanonična mapa je domača mapa sama, skrita mapa v njej (~/.ssh …) ali ~/Library (obeski, žetoni): nikoli native
    /// ali `minigw run`, za vsako shemo in tudi prek povezave (npr. ~/Google Drive → ~/Library/CloudStorage).
    public static func homeSecret(_ dir: String, home: String = NSHomeDirectory()) -> Bool {
        guard let real = Sync.real(URL(fileURLWithPath: home))?.path, real != "/" else { return false }
        // Firmlink: /System/Volumes/Data/Users/x je ista mapa kot /Users/x.
        for h in [real, "/System/Volumes/Data" + real] {
            if dir == h { return true }
            guard dir.hasPrefix(h + "/"), let first = dir.dropFirst(h.count + 1).split(separator: "/").first else { continue }
            if first.hasPrefix(".") || first.caseInsensitiveCompare("Library") == .orderedSame { return true }
        }
        return false
    }

    /// #74: samodejna shema domače mape (ime = uporabnik, ki se prijavi; `sharing -l` je ne izpiše) le za uporabnika
    /// routerja in le, ko je ne izklopi `VirtualHomeShares` = false. Izrecna shema z istim imenom ima prednost.
    /// Mapa ostane v dovoljenih mapah; skrite mape in Library domače mape niso nikoli (resolve).
    public static func withHomeShare(_ shares: [String: String], virtualHomes: Bool?, user: String = NSUserName(),
                                     home: String = NSHomeDirectory()) -> [String: String] {
        guard virtualHomes != false, !user.isEmpty,
              !shares.keys.contains(where: { $0.caseInsensitiveCompare(user) == .orderedSame }) else { return shares }
        return shares.merging([user: home]) { a, _ in a }
    }

    /// Shema + relativna pot → mapa tega Maca; nil, če sheme ni, pot pobegne iz nje (»..«, povezava) ali mapa ni v
    /// dovoljenih mapah (`roots`, Settings → Allowed folders). Shema brez razlike v velikih črkah (SMB).
    /// Nikoli homeSecret (domača mapa sama, ~/.ssh …, ~/Library), tudi ko je domača mapa v dovoljenih mapah.
    public static func resolve(share: String, path rel: String, shares: [String: String], roots: [String], scratch: URL? = nil,
                               home: String = NSHomeDirectory()) -> URL? {
        guard let base = shares.first(where: { $0.key.caseInsensitiveCompare(share) == .orderedSame })?.value,
              let root = Sync.real(URL(fileURLWithPath: base)) else { return nil }
        let comps = rel.split(separator: "/", omittingEmptySubsequences: false).map(String.init)
        guard rel.isEmpty || !comps.contains(where: { $0.isEmpty || $0 == "." || $0 == ".." || $0.contains("\\") || $0.contains("\0") })
        else { return nil }
        guard let dir = Sync.real(rel.isEmpty ? root : root.appendingPathComponent(rel)),
              dir.path == root.path || dir.path.hasPrefix(root.path + "/"), !homeSecret(dir.path, home: home),
              ClaudeCLI.resolveCwd(dir.path, roots: roots, scratch: scratch) != nil else { return nil }
        return dir  // kanonična: označba se piše z O_NOFOLLOW_ANY
    }

    /// Dovoljen ukaz za `minigw run`: prvi argument natanko eden s seznama (Settings → minigw run).
    public static func commandAllowed(_ argv: [String], list: String) -> Bool {
        guard let first = argv.first, !first.isEmpty else { return false }
        return list.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }.contains(first)
    }

    /// Obramba v globino, ne varnostna meja (začne z allow default): run je za naprave, ki jim zaupaš svoj uporabniški račun.
    /// Peskovnik za `minigw run`: pisanje le v mapo in predpomnilnike gradnje (ne v .git, nastavitve Maven in SwiftPM),
    /// branje povsod razen skrivnosti uporabnika, omrežje po izbiri naprave. Poti so dobesedne: če katera obstaja in
    /// njena kanonična pot ni ista (povezava), vrne nil (zamenjava mape s povezavo ne razširi pisanja).
    /// Preizkušeno z mvn package, swift build --disable-sandbox in xcodebuild build: nobena prepoved ni bila odveč.
    /// Nastavitve gradnje, ki jih izvede naslednja gradnja lastnika (zunaj peskovnika): nikoli pisanje iz peskovnika.
    /// `paths` dobesedno in kanonično (peskovnik primerja razrešene poti; ~/.swiftpm/configuration je povezava),
    /// `regexes` za vzorce (nastavitve Maven, config in hooks repozitorijev SwiftPM).
    public static func buildCacheDenies(home: String = NSHomeDirectory()) -> (paths: [String], regexes: [String]) {
        let literal = ["\(home)/.swiftpm/configuration", "\(home)/.swiftpm/security",
                       "\(home)/Library/org.swift.swiftpm/configuration", "\(home)/Library/org.swift.swiftpm/security",
                       "\(home)/.m2/extensions.xml", "\(home)/.m2/settings.xml", "\(home)/.m2/settings-security.xml",
                       "\(home)/.m2/toolchains.xml",
                       // Paket copilot (index.js …), ki ga copilot ob vsakem zagonu naloži nepreverjenega (C1).
                       "\(home)/Library/Caches/copilot"]
        var seen = Set<String>()
        let paths = literal.flatMap { p in Sync.real(URL(fileURLWithPath: p)).map { $0.path == p ? [p] : [p, $0.path] } ?? [p] }
            .filter { seen.insert($0).inserted }
        let e = { (p: String) in "^" + NSRegularExpression.escapedPattern(for: p) }
        return (paths, [e(home + "/.m2/settings") + "[^/]*\\.xml$",
                        e(home + "/Library/Caches/org.swift.swiftpm/repositories/") + "[^/]+/(config|hooks)(/|$)",
                        e(home + "/Library/org.swift.swiftpm/repositories/") + "[^/]+/(config|hooks)(/|$)"])
    }

    /// Edini dovoljenji zunaj Scratch in mape gradnje (#24: preizkušeno z mvn package, swift build in xcodebuild build
    /// .xcodeproj brez njiju, brez /private/tmp in z zasebnim TMPDIR v Scratch): Foundation na macOS za NSTemporaryDirectory
    /// in mapo za zamenjavo vnosa bere le confstr(DARWIN_USER_TEMP_DIR), TMPDIR prezre (okolje tega ne preusmeri).
    /// - TemporaryItems/NSIRD_…: vsako atomarno pisanje Foundation (Data.write(.atomic)) v mapo na zagonskem disku; brez
    ///   njega swift build (manifest.json v .build) in xcodebuild (DerivedData) ne uspeta.
    /// - TemporaryDirectory.XXXXXX: korak Ld storitve Swift Build (swift build) dobi okolje brez TMPDIR, zato swiftc za
    ///   povezovanje ustvari začasno mapo v DARWIN_USER_TEMP_DIR; brez nje swift build ne poveže programa.
    /// Pisanje le znotraj takih map in le nove take mape (nikoli datoteka ali povezava na tem mestu): vnosov TemporaryItems
    /// in obstoječih TemporaryDirectory.* ni mogoče preimenovati, izbrisati ali zamenjati. Mapa sama (xcrun_db) in
    /// DARWIN_USER_CACHE_DIR ostaneta zaprti. ponytail: vsebino sočasne mape drugega procesa zagon lahko spremeni (I4, #24);
    /// peskovnik ne loči svojih map od tujih, Foundation pa druge poti ne pozna.
    /// - Mapa `dir` na drugem disku (npr. /Volumes/Java): Foundation kopijo shranjevanja da na ta disk,
    ///   <disk>/.TemporaryItems/folders.<uid>/TemporaryItems/NSIRD_… (`volumeTempItems`); enako pravilo le za nove NSIRD_*
    ///   tam, in nove (manjkajoče) mape na poti do njih, nič drugega na disku.
    /// `dirs`: mapa gradnje in mape v Scratch (zagon, DerivedData), ki so lahko vsaka na svojem disku.
    static func darwinTempRules(dirs: [String] = []) -> String? {
        guard let t = darwinTemp() else { return nil }
        let te = NSRegularExpression.escapedPattern(for: t)
        var rules = "(allow file-write* (regex #\"^\(te)/TemporaryItems/NSIRD_[^/]+/\") (regex #\"^\(te)/TemporaryDirectory\\.[^/]+/\"))\n"
            + "(allow file-write-create (require-all (vnode-type DIRECTORY)"
            + " (regex #\"^\(te)/(TemporaryItems/NSIRD_[^/]+|TemporaryDirectory\\.[^/]+)$\")))\n"
        var seen = Set<String>()
        for ti in dirs.compactMap({ volumeTempItems($0, temp: t) }) where seen.insert(ti).inserted {
            let ve = NSRegularExpression.escapedPattern(for: ti)
            let parents = [ti, (ti as NSString).deletingLastPathComponent, ((ti as NSString).deletingLastPathComponent as NSString).deletingLastPathComponent]
            let q = { (p: String) in "\"" + p.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"") + "\"" }
            rules += "(allow file-write* (regex #\"^\(ve)/NSIRD_[^/]+/\"))\n"
                + "(allow file-write-create (require-all (vnode-type DIRECTORY) (require-any (regex #\"^\(ve)/NSIRD_[^/]+$\")"
                + parents.map { " (literal \(q($0)))" }.joined() + ")))\n"
        }
        return rules
    }

    /// DARWIN_USER_TEMP_DIR (ali `key`, npr. _CS_DARWIN_USER_CACHE_DIR) gatewaya, kanonično; Foundation ga uporabi ne
    /// glede na TMPDIR.
    static func darwinTemp(_ key: Int32 = _CS_DARWIN_USER_TEMP_DIR) -> String? {
        var b = [CChar](repeating: 0, count: 1024)
        guard confstr(key, &b, b.count) > 0 else { return nil }
        return Sync.real(URL(fileURLWithPath: String(cString: b)))?.path
    }

    static let runDirPrefix = "dev.trojar.minigateway.run-"

    /// #72: DARWIN_USER_TEMP_DIR in DARWIN_USER_CACHE_DIR zagona sta <T>/<suffix> in <C>/<suffix>
    /// (DIRHELPER_USER_DIR_SUFFIX v `runEnv`); povezavi na <runTmp>/T in <runTmp>/C ju preusmerita v Scratch (tudi
    /// Swift Build: mkdtemp(swbuild.tmp.*) za Info.plist testnega svežnja in svežnja virov, FileManager.temporaryDirectory
    /// TMPDIR prezre). Brez obeh povezav zagona ne sme biti: libSystem bi sam ustvaril <T>/<suffix>, ki ga ni mogoče
    /// izbrisati (sunlnk). Vrne povezavi ali nil (in ne pusti nobene).
    static func linkRunDirs(_ realTmp: String, suffix: String) -> [String]? {
        var made: [String] = []
        for (key, sub) in [(_CS_DARWIN_USER_TEMP_DIR, "T"), (_CS_DARWIN_USER_CACHE_DIR, "C")] {
            guard let base = darwinTemp(key), symlink(realTmp + "/" + sub, base + "/" + suffix) == 0 else {
                unlinkRunDirs(made); return nil
            }
            made.append(base + "/" + suffix)
        }
        return made
    }

    /// Odstrani povezave zagona (le povezave, nikoli mapo na tem mestu).
    static func unlinkRunDirs(_ links: [String]) {
        for l in links { var st = stat(); if lstat(l, &st) == 0, st.st_mode & S_IFMT == S_IFLNK { unlink(l) } }
    }

    /// #72: mape kopij shranjevanja, ki jih `darwinTempRules` dovoli ustvariti: NSIRD_* v TemporaryItems (zagonski disk
    /// in diski map `dirs`) in TemporaryDirectory.* v T. Posnetek pred zagonom in po njem (`removeSaveCopies`).
    static func saveCopies(dirs: [String], temp: String? = darwinTemp()) -> Set<String> {
        guard let t = temp else { return [] }
        func list(_ p: String, _ prefix: String) -> [String] {
            ((try? FileManager.default.contentsOfDirectory(atPath: p)) ?? []).filter { $0.hasPrefix(prefix) }.map { p + "/" + $0 }
        }
        let items = [t + "/TemporaryItems"] + dirs.compactMap { volumeTempItems($0, temp: t) }
        return Set(items.flatMap { list($0, "NSIRD_") } + list(t, "TemporaryDirectory."))
    }

    /// #72: po zagonu (in uboju skupine) odstrani mape kopij shranjevanja, nastale med zagonom (v `after`, ne v `before`):
    /// peskovnik jih lahko le ustvari, ne izbriše, zato bi ostale. Le prave mape tega uporabnika, prazne ali le z
    /// (prazno) datoteko .keep-directory (swiftc), rojene od `since`; nikoli obstoječe, nikoli druge datoteke, nikoli povezave.
    /// ponytail: tuja sočasna gradnja lahko ustvari mapo z istim vzorcem; zato le mape, ki se `settled` s niso spremenile
    /// (Foundation mapo napolni takoj ob nastanku, rmdir neprazne ne izbriše). Vrne odstranjene.
    @discardableResult
    static func removeSaveCopies(after: Set<String>, before: Set<String>, since: Date, settled: TimeInterval = 2) -> [String] {
        var removed: [String] = []
        for p in after.subtracting(before).sorted() {
            var st = stat()
            guard lstat(p, &st) == 0, st.st_mode & S_IFMT == S_IFDIR, st.st_uid == getuid(),
                  st.st_birthtimespec.tv_sec >= Int(since.timeIntervalSince1970),  // rojena med zagonom
                  Double(st.st_mtimespec.tv_sec) <= Date().timeIntervalSince1970 - settled,
                  let names = try? FileManager.default.contentsOfDirectory(atPath: p) else { continue }
            if names == [".keep-directory"] {
                var k = stat()
                guard lstat(p + "/.keep-directory", &k) == 0, k.st_mode & S_IFMT == S_IFREG, k.st_size == 0 else { continue }
                unlink(p + "/.keep-directory")
            } else if !names.isEmpty { continue }
            if rmdir(p) == 0 { removed.append(p) }
        }
        return removed
    }

    /// <disk>/.TemporaryItems/folders.<uid>/TemporaryItems diska mape `dir` (kanonično), če ni disk začasne mape `temp`
    /// (zagonski disk); sicer nil. Tako izbere Foundation mapo za zamenjavo vnosa (preizkušeno na APFS /Volumes/…).
    static func volumeTempItems(_ dir: String, temp: String) -> String? {
        var a = stat(), t = stat()
        guard stat(dir, &a) == 0, stat(temp, &t) == 0, a.st_dev != t.st_dev,
              let vol = (try? URL(fileURLWithPath: dir).resourceValues(forKeys: [.volumeURLKey]))?.volume,
              let root = Sync.real(vol)?.path, root != "/" else { return nil }
        return root + "/.TemporaryItems/folders.\(getuid())/TemporaryItems"
    }

    /// Pot v narekovajih profila Seatbelt.
    static func sbQuote(_ p: String) -> String { "\"" + p.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"") + "\"" }

    /// Peskovnik primerja razrešene poti: vsako pravilo za dobesedno in (če obstaja) kanonično pot (~/.swiftpm/configuration → …).
    static func sbBoth(_ p: String) -> [String] { Sync.real(URL(fileURLWithPath: p)).map { $0.path == p ? [p] : [p, $0.path] } ?? [p] }

    /// `(<kind> "<pot>")` za vsako pot (dobesedno in kanonično, brez dvojnikov), z vodilnim presledkom.
    static func sbRules(_ kind: String, _ paths: [String]) -> String {
        var seen = Set<String>()
        return paths.flatMap(sbBoth).filter { seen.insert($0).inserted }.map { " (\(kind) \(sbQuote($0)))" }.joined()
    }

    /// `runTmp`: TMPDIR in ModuleCache tega zagona (v Scratch, ki je sicer skrit); `derivedData`: DerivedData mape (Scratch).
    /// `writable`: namesto mape in predpomnilnikov gradnje (agent Copilot: le mapa s pisanjem, sicer nič).
    /// `visible`: izrecna pot v skriti mapi (sinhronizirana kopija ali klon iz ShareHub), ki ostane vidna (pisljiva, če je
    /// v `writable`); nikoli izpeljana iz `dir` (R3).
    static func sandboxProfile(dir: String, home: String = NSHomeDirectory(), network: Bool, hidden: [String] = [], routerPort: Int? = nil,
                               runTmp: String? = nil, derivedData: String? = nil, writable only: [String]? = nil, visible: String? = nil) -> String? {
        let writable = only ?? ([dir] + buildCaches(home: home))
        for p in writable where FileManager.default.fileExists(atPath: p) && Sync.real(URL(fileURLWithPath: p))?.path != p { return nil }
        let q = Native.sbQuote
        func rules(_ kind: String, _ paths: [String]) -> String { Native.sbRules(kind, paths) }
        let denies = buildCacheDenies(home: home)
        let (secretDirs, secretFiles) = Native.homeSecretPaths(home: home)
        return "(version 1)\n(allow default)\n(deny file-write*)\n"
            + "(allow file-write* (regex #\"^/dev/\")" + writable.map { " (subpath \(q($0)))" }.joined() + ")\n"
            + (darwinTempRules(dirs: [dir] + [runTmp, derivedData].compactMap { $0 }) ?? "")
            // Skrite mape (Scratch): ne vsebina, seznam in pisanje; metapodatki (stat) da, sicer mkdir -p in realpath v
            // dovoljeni podmapi ne delujeta. Izrecno vidna mapa seje v njej (sinhronizirana kopija, klon) spet le ta.
            // Dovolitev mora imenovati file-read-data: file-read* ne preglasi ožje prepovedi.
            + (hidden.isEmpty ? "" : "(deny file-read-data file-write*" + rules("subpath", hidden) + ")\n")
            + (visible.map { "(allow file-read* file-read-data" + rules("subpath", [$0]) + ")\n" } ?? "")
            + (visible.flatMap { writable.contains($0) ? "(allow file-write*" + rules("subpath", [$0]) + ")\n" : nil } ?? "")
            + "(deny file-write*" + rules("subpath", [dir + "/.git"] + denies.paths)
            // tudi ugnezdeni repozitoriji (nastavitve in hooki zunanjega git); ».git« sam ne (preimenovanje, zamenjava z datoteko gitdir)
            + " (regex #\"/\\.git/(config|config\\.worktree|hooks|info|commondir|worktrees|modules/.*/(config|config\\.worktree|hooks|info|commondir|worktrees))(/|$)\") (regex #\"/\\.git$\")"
            // #113: the rules above check the two paths of a rename, not the folders above them (`mv n/.git/modules n/m`, write m/sub/config, move back)
            + " (regex #\"/\\.git/modules(/[^/]+)?$\")"
            + denies.regexes.map { " (regex #\"" + $0.replacingOccurrences(of: "\"", with: "\\\"") + "\")" }.joined() + ")\n"
            + "(deny file-read*" + rules("subpath", secretDirs) + rules("literal", secretFiles) + ")\n"
            // Nastavitve aplikacije: datoteka in domena cfprefsd skupaj (le ena od obeh branja ne prepreči).
            + "(deny file-read* file-write*" + rules("subpath", [home + "/Library/Preferences/dev.trojar.minigateway.plist"]) + ")\n"
            + ([runTmp, derivedData].compactMap { $0 }.isEmpty ? ""
               : "(allow file-read* file-read-data file-write*" + rules("subpath", [runTmp, derivedData].compactMap { $0 }) + ")\n")
            // Sistemske storitve mimo datotek: nastavitve (cfprefsd), opravila launchd, odpiranje aplikacij, Apple Events.
            // mvn, swift build in xcodebuild delujejo brez izjem.
            + "(deny user-preference-write)\n(deny user-preference-read (preference-domain \"dev.trojar.minigateway\"))\n"
            + "(deny job-creation)\n(deny lsopen)\n(deny appleevent-send)\n"
            + "(deny mach-lookup (global-name \"com.apple.coreservices.launchservicesd\"))\n"
            // Vtičnice unix (npr. docker.sock: »docker run -v $HOME« bi obšel peskovnik) le za DNS in syslog (F1);
            // vrata routerja nikoli (F2), tudi z omrežjem.
            + "(deny network-outbound (remote unix-socket))\n"
            + "(allow network-outbound (remote unix-socket (path-literal \"/private/var/run/mDNSResponder\"))"
            + " (remote unix-socket (path-literal \"/private/var/run/syslog\")))\n"
            + (routerPort.map { "(deny network-outbound (remote ip \"localhost:\($0)\"))\n" } ?? "")
            + (network ? "" : "(deny network-outbound (remote ip))\n(deny mach-lookup (global-name-regex #\"^com\\.apple\\.nsurlsessiond\"))\n")
    }

    /// Skrivnosti domače mape, ki jih peskovniki ne dajo brati (mape, datoteke): skupno `sandboxProfile` in `claudeRestrictedProfile`.
    static func homeSecretPaths(home: String) -> (dirs: [String], files: [String]) {
        ([".ssh", ".aws", ".gnupg", ".config", ".docker", ".kube", "Library/Keychains", "Library/Cookies",
          "Library/Application Support", "Library/Containers", "Library/Group Containers", "Library/Mail",
          "Library/Messages"].map { home + "/" + $0 },
         [".netrc", ".git-credentials", ".npmrc", ".pypirc", ".gradle/gradle.properties", ".zsh_history",
          ".bash_history"].map { home + "/" + $0 })
    }

    /// Mapa pogovora Claude Code v `~/.claude/projects` za kanonično pot seje (preverjeno z `claude -p`): vsaka enota UTF-16 razen črk in številk v »-«; nad 200 znaki prvih 200
    /// znakov, »-« in zgostitev poti (31-hash po enotah UTF-16, abs, osnova 36; npr. pot 266 znakov → `…-forq4m`).
    static func claudeProjectFolder(_ realPath: String) -> String {
        let slug = String(String.UnicodeScalarView(realPath.utf16.map { u in
            (u < 128 && CharacterSet.alphanumerics.contains(Unicode.Scalar(u)!)) ? Unicode.Scalar(u)! : "-"
        }))
        guard slug.count > 200 else { return slug }
        var h: Int32 = 0
        for u in realPath.utf16 { h = h &* 31 &+ Int32(u) }  // (h << 5) - h + u in JS, 32-bit
        return String(slug.prefix(200)) + "-" + String(UInt32(bitPattern: h == Int32.min ? h : abs(h)), radix: 36)
    }

    /// 0.6.0: druga, jedrna plast Claude CLI brez »Allow local tools« (pravila orodij Claude Code ostanejo nespremenjena in so prva plast): proces `claude`
    /// teče v tem profilu, tako da jedro zavrne branje in pisanje zunaj naštetega, tudi če pravila Claude Code odpovedo (0.5.27). PRIVZETO ZAVRNJENO
    /// (branje in pisanje datotek), dovoljeno le (vse preverjeno s pravimi zagoni `claude -p`: zagon, prijava, odgovor, Read, Grep, Glob, Write, Edit, nadaljevanje pogovora):
    /// - sistem: /usr/lib, /usr/share, /System, /private/var/db/{dyld,timezone}, TLS (/private/etc/ssl, hosts, resolv.conf), naprave /dev/{null,tty,dtracehelper} (pisanje) in
    ///   /dev/{random,urandom,zero}, metapodatki (stat) povsod;
    /// - program claude (dobesedno, kanonično), zasebna začasna mapa zagona `tmp` (CLAUDE_CODE_TMPDIR in TMPDIR, bralno in pisalno);
    /// - mapa seje in preverjene dovoljene mape (branje; pisanje le z `writable`: pisalna orodja nastavljena in seja ni le za branje); v pisalnih mapah je `.git` (vse, tudi
    ///   gitDenies/submoduleDenies in `.git` kot datoteka) in z `folderSettings` (viri nastavitev project/local) tudi `.claude` zavrnjen za pisanje, kot pravila orodij (gitDataEditDenies,
    ///   claudeSettingsEditDenies);
    /// - prijava: `~/Library/Keychains/login.keychain-db*` (branje in pisanje: osvežitev žetona; pisanje same datoteke je potrebno, preverjeno), `metadata.keychain-db*`, `.fl*` (branje),
    ///   mapa sama, /usr/bin/security; brez podmape iCloud/podatkovne zaščite. Posebej: `~/.claude.json` je SAMO ZA BRANJE (Claude Code piše vanj stanje, ki ga zagon ne potrebuje; brez pisanja
    ///   zagoni delujejo; pisanje bi odprlo globalno nastavitev lastnika: strežnike MCP, zaupanje projektom);
    /// - ~/.claude: SEZNAM DOVOLJENEGA: bere se le `dev-mods` (brez branja te mape Claude Code zavrne orodja za pisanje z »Permission … denied«); pogovor te seje: `projects/<mapa seje>`
    ///   (le ustvarjanje mape: file-write-create, ne spreminjanje) in z `sessionID` le datoteke `<id>.*` in `<id>/` (branje in pisanje; nadaljevanje pogovora deluje; tuji pogovori v isti mapi, ker
    ///   ime mape ni enolično, niso dostopni, tudi seznam mape ne); brez `sessionID` cela mapa; z `userSettings` (vir nastavitev `user`) še branje `settings.json`, sicer ga Claude
    ///   Code brez opozorila ne bi videl. NE pišejo se `session-env`, `sessions`, `cache`, `~/.claude.json` (zagoni delujejo brez; zavrnitve so opozorila v dnevniku jedra).
    ///   Zavrnjeno: shell-snapshots, .credentials.json, debug, todos, plans, tasks, ide, teams, statsig, plugins, telemetry, CLAUDE.md, history, `projects/<slug>/memory`, drugi projekti.
    ///   Samostojna mapa nastavitev na zagon (CLAUDE_CONFIG_DIR) ni mogoča: Keychain hrani prijavo pod imenom, ki je odvisno od te mape (izmerjeno: »Not logged in«);
    /// - omrežje: ven le tcp 443 (api.anthropic.com; naslov ni določljiv po imenu, torej katerikoli gostitelj na 443), DNS (udp 53, mDNSResponder), vtičnica syslog. Vsa druga vrata so zaprta
    ///   na VSAKEM naslovu (tudi na lastnem naslovu LAN: pravilo je po vratih, ne po naslovu), `denyPorts` (vrata routerja) še izrecno, localhost nikoli; brez `network-bind` in `network-inbound`.
    /// Mapa seje je lahko v skriti mapi (mounts/<uuid>, Scratch/sync/…): ker je privzeto vse zavrnjeno, je dovoljena le ta pot, ostalo (sosednje seje,
    /// nastavitve, Scratch) ne. Skrita mapa ali skrivnost domače mape, ki je V dovoljeni mapi (ne obratno), je izrecno zavrnjena.
    /// nil: pot ni kanonična (povezava; pisanje bi šlo drugam), je korenski imenik ali vsebuje nadzorni znak (profil bi se razlomil): zagon se zavrne (ClaudeCLI), ne teče brez plasti.
    /// Velike in male črke: Seatbelt primerja poti na APFS brez razlikovanja (preverjeno: pravilo za `.git` zavrne tudi `.GIT`, `.Git`), enako pravila Claude Code (preverjeno s 2.1.322:
    /// navadne globe in razredi `[gG]` ujamejo vsako obliko črk, Read in Edit, dovoli in zavrni), zato vzorci ostanejo kot so.
    static func claudeRestrictedProfile(session: String, folders: [String], writable: Bool, tmp: String, exe: String,
                                        home: String = NSHomeDirectory(), hidden: [String] = [], folderSettings: Bool = false, userSettings: Bool = false,
                                        sessionID: String? = nil, denyPorts: [Int] = []) -> String? {
        // a trailing slash would make the prefix `//` (no deny below would match); the root itself is never a grant (the gateway refuses it, AllowedFolders.paths, and any folder around the app
        // folder or Scratch, overlapsGatewayFolder, which includes every ancestor of the home folder)
        let granted = ([session] + folders).map { $0.count > 1 && $0.hasSuffix("/") ? String($0.dropLast()) : $0 }
        guard !granted.contains("/") else { return nil }
        let all = granted + [tmp, exe, home] + hidden
        guard !all.contains(where: { $0.unicodeScalars.contains { $0.value < 0x20 || $0.value == 0x7f } }) else { return nil }
        for p in granted + [tmp] where FileManager.default.fileExists(atPath: p) && Sync.real(URL(fileURLWithPath: p))?.path != p { return nil }
        func rules(_ kind: String, _ paths: [String]) -> String { Native.sbRules(kind, paths) }
        func inside(_ a: String, _ b: String) -> Bool { a.hasPrefix(b + "/") }
        func re(_ s: String) -> String { NSRegularExpression.escapedPattern(for: s) }
        let h = Sync.real(URL(fileURLWithPath: home))?.path ?? home
        let claude = h + "/.claude"
        let (secretDirs, secretFiles) = Native.homeSecretPaths(home: home)
        let hSecrets = home == h ? ([], []) : Native.homeSecretPaths(home: h)
        let contained = (hidden + secretDirs + secretFiles + hSecrets.0 + hSecrets.1 + [claude])
            .filter { s in granted.contains { inside(s, $0) } }
        let folder = claude + "/projects/" + Native.claudeProjectFolder(session)
        // the conversation of this run: its files only (a UUID: nothing else goes into a regex); without an id the whole folder
        let project: String
        if let id = sessionID, id.range(of: #"^[0-9a-fA-F-]{8,64}$"#, options: .regularExpression) != nil {
            project = "(allow file-write-create" + rules("literal", [folder]) + ")\n(allow file-read* file-write* (regex #\"^" + re(folder + "/" + id) + "(\\.|/|$)\"))\n"
        } else {
            project = "(allow file-read* file-write*" + rules("subpath", [folder]) + ")\n"
        }
        // the file tools never touch `.git` (the rule layer: gitDataEditDenies denies `.git/**` and the entry, which includes gitDenies and submoduleDenies) nor, with the
        // folder settings read, `.claude`: the same for the kernel, in every writable granted folder, nested too
        let guarded = writable ? granted.map { g in " (regex #\"^" + re(g) + "/(.*/)?\\.git(/|$)\")" + (folderSettings ? " (regex #\"^" + re(g) + "/(.*/)?\\.claude(/|$)\")" : "") }.joined() : ""
        return "(version 1)\n(allow default)\n(deny file-read* file-write*)\n(allow file-read-metadata)\n(allow file-read* (literal \"/\"))\n"
            + "(allow file-read*" + rules("subpath", ["/usr/lib", "/usr/share", "/System", "/private/var/db/dyld", "/private/var/db/timezone", "/private/etc/ssl"])
            + rules("literal", ["/private/etc/hosts", "/private/etc/resolv.conf", "/dev/random", "/dev/urandom", "/dev/zero"]) + ")\n"
            + "(allow file-read* file-write*" + rules("literal", ["/dev/null", "/dev/tty", "/dev/dtracehelper"]) + ")\n"
            + "(allow file-read*" + rules("literal", [exe]) + ")\n"
            + "(allow file-read*" + rules("subpath", granted) + ")\n"
            + (writable ? "(allow file-write*" + rules("subpath", granted) + ")\n" : "")
            + (contained.isEmpty ? "" : "(deny file-read* file-write*" + rules("subpath", contained) + ")\n")
            + (guarded.isEmpty ? "" : "(deny file-write*" + guarded + ")\n")
            + "(allow file-read* file-write*" + rules("subpath", [tmp]) + ")\n"
            // login (Keychain): `security` reads and, when the token is refreshed, writes the login keychain with its sidecars (-shm, -wal, .sb-…); without the write a refresh fails after the
            // server has rotated the refresh token (the login would be lost for every run); it needs the folder itself, metadata.keychain-db, the .fl lock files and /usr/bin/security (code signature)
            + "(allow file-read* file-write* (regex #\"^" + re(h + "/Library/Keychains/login.keychain-db") + "\"))\n"
            + "(allow file-read* (regex #\"^" + re(h + "/Library/Keychains/") + "(metadata\\.keychain-db|\\.fl)\")"
            + rules("literal", [h + "/Library/Keychains", "/usr/bin/security", h + "/.claude.json"]) + ")\n"
            + "(allow file-read*" + rules("subpath", [claude + "/dev-mods"]) + (userSettings ? rules("literal", [claude + "/settings.json"]) : "") + ")\n"
            + project
            + "(deny network-outbound)\n(deny network-bind)\n(deny network-inbound)\n"
            + "(deny signal (target others))\n"  // a run signals only its own processes (its children share the profile), nothing outside it
            + "(allow network-outbound (remote tcp \"*:443\") (remote udp \"*:53\") (remote unix-socket (path-literal \"/private/var/run/mDNSResponder\"))"
            + " (remote unix-socket (path-literal \"/private/var/run/syslog\")))\n"
            + "(deny network-outbound (remote ip \"localhost:*\"))\n"
            + denyPorts.map { "(deny network-outbound (remote ip \"*:\($0)\"))\n" }.joined()
    }

    /// Pisanje, ki ga gradnja potrebuje zunaj mape: Maven, SwiftPM (kanonične). Ne ~/Library/Developer (#72): DerivedData
    /// je v Scratch (-derivedDataPath, `makeDerivedData`); preverjeno z xcodebuild (paket, .xcodeproj) in swift build. Ne /private/tmp (#24): začasne
    /// datoteke so v zasebni mapi zagona v Scratch (`runEnv`), deljena /tmp ni potrebna.
    /// Ne ~/Library/Caches (C1): tam so programi, ki jih aplikacije naložijo brez preverjanja (npr. ~/Library/Caches/copilot).
    /// Preverjeno: mvn package, swift build (z odvisnostjo; SwiftPM brez svojega predpomnilnika le opozori) in
    /// xcodebuild build projekta .xcodeproj delujejo brez njega.
    /// Ne DARWIN_USER_TEMP_DIR/DARWIN_USER_CACHE_DIR (/var/folders/…): predpomnilnik xcrun bi izvedel podtaknjen program.
    /// Gradnja ima svoj TMPDIR in ModuleCache (`runTmp` v sandboxProfile); iz DARWIN_USER_TEMP_DIR le `darwinTempRules`.
    static func buildCaches(home: String = NSHomeDirectory()) -> [String] {
        ["\(home)/.m2", "\(home)/.swiftpm", "\(home)/Library/org.swift.swiftpm"]
    }

    /// Procesi (istega uporabnika, razen tega), ki imajo pisalni konec cevi, katere bralni konec je `fd` tega procesa.
    static func pipeWriters(of fd: Int32) -> [pid_t] {
        let size = Int32(MemoryLayout<pipe_fdinfo>.size)
        var mine = pipe_fdinfo()
        guard proc_pidfdinfo(getpid(), fd, PROC_PIDFDPIPEINFO, &mine, size) == size else { return [] }
        let peer = mine.pipeinfo.pipe_peerhandle
        let n = proc_listallpids(nil, 0)
        guard n > 0 else { return [] }
        var pids = [pid_t](repeating: 0, count: Int(n) + 64)
        let count = proc_listallpids(&pids, Int32(pids.count * MemoryLayout<pid_t>.size))
        var out: [pid_t] = []
        for pid in pids.prefix(max(0, Int(count))) where pid > 0 && pid != getpid() {
            let bytes = proc_pidinfo(pid, PROC_PIDLISTFDS, 0, nil, 0)
            guard bytes > 0 else { continue }
            var fds = [proc_fdinfo](repeating: proc_fdinfo(), count: Int(bytes) / MemoryLayout<proc_fdinfo>.stride + 8)
            let got = proc_pidinfo(pid, PROC_PIDLISTFDS, 0, &fds, Int32(fds.count * MemoryLayout<proc_fdinfo>.stride))
            for f in fds.prefix(max(0, Int(got)) / MemoryLayout<proc_fdinfo>.stride) where f.proc_fdtype == PROX_FDTYPE_PIPE {
                var pi = pipe_fdinfo()
                if proc_pidfdinfo(pid, f.proc_fd, PROC_PIDFDPIPEINFO, &pi, size) == size, pi.pipeinfo.pipe_handle == peer { out.append(pid); break }
            }
        }
        return out
    }

    /// Okolje `minigw run` (#24): vse začasne mape gradnje v `runTmp`, zasebni mapi zagona v Scratch (nikoli $TMPDIR,
    /// /tmp ali domača mapa): TMPDIR, TMP, TEMP, ModuleCache clang in java.io.tmpdir vsakega JVM (JAVA_TOOL_OPTIONS:
    /// Maven, viljuške surefire, Gradle in njegov demon; Java na macOS TMPDIR prezre). Brez skrivnosti agentov in SSH agenta.
    /// `suffix`: DIRHELPER_USER_DIR_SUFFIX (#72, `linkRunDirs`), le skupaj z obema povezavama.
    static func runEnv(_ base: [String: String], runTmp: URL, suffix: String? = nil) -> [String: String] {
        var env = base
        for k in env.keys where k.hasPrefix("ANTHROPIC_") || k.hasPrefix("CLAUDE_CODE_") || k == "CLAUDECODE" || k == "SSH_AUTH_SOCK" { env[k] = nil }
        env["PATH"] = (env["PATH"].map { $0 + ":" } ?? "") + "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
        env["TMPDIR"] = runTmp.path + "/"; env["TMP"] = runTmp.path; env["TEMP"] = runTmp.path
        env["CLANG_MODULE_CACHE_PATH"] = runTmp.appendingPathComponent("ModuleCache").path
        // V narekovajih le s presledkom (Scratch na »Fast SSD«; JDK 9+ jih razčleni, JDK 8 jih pusti v poti).
        // Narekovaja v poti scratchProblem ne dovoli.
        let jt = runTmp.path.contains(" ") ? "\"" + runTmp.path + "\"" : runTmp.path
        env["JAVA_TOOL_OPTIONS"] = (env["JAVA_TOOL_OPTIONS"].map { $0 + " " } ?? "") + "-Djava.io.tmpdir=" + jt
        // Predpomnilnik xcrun le tega zagona (v runTmp, izbriše se z njim): lastnikovega (DARWIN_USER_TEMP_DIR, xcrun
        // DIRHELPER_USER_DIR_SUFFIX prezre) ne piše, brez predpomnilnika pa je vsak klic ~1,5 s (Swift Build ~23 klicev).
        env["xcrun_db"] = runTmp.appendingPathComponent("xcrun_db").path; env["xcrun_nocache"] = nil
        env["DIRHELPER_USER_DIR_SUFFIX"] = suffix
        return env
    }

    /// #24: ustvari zasebno mapo zagona (z ModuleCache ter T in C za `linkRunDirs`, 0700); vrne njeno kanonično pot ali nil (gradnja brez nje bi
    /// padla šele z »Operation not permitted«).
    static func makeRunTmp(_ runTmp: URL) -> String? {
        for sub in ["ModuleCache", "T", "C"] {
            guard (try? FileManager.default.createDirectory(at: runTmp.appendingPathComponent(sub), withIntermediateDirectories: true,
                                                            attributes: [.posixPermissions: 0o700])) != nil else { return nil }
        }
        return Sync.real(runTmp)?.path
    }

    /// #72: DerivedData mape `dir` v `base` (<Scratch>/deriveddata/<16 hex SHA-256 poti>), ostane med zagoni (hitre
    /// ponovne gradnje). Gradnja jo lahko zamenja (povezava, datoteka): taka se odstrani in mapa ustvari znova. Vrne
    /// kanonično pot ali nil.
    static func makeDerivedData(_ base: URL, dir: String) -> String? {
        let name = SHA256.hash(data: Data(dir.utf8)).prefix(8).map { String(format: "%02x", $0) }.joined()
        let d = base.appendingPathComponent(name, isDirectory: true)
        var st = stat()
        if lstat(d.path, &st) == 0, st.st_mode & S_IFMT != S_IFDIR { unlink(d.path) }
        guard (try? FileManager.default.createDirectory(at: d, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])) != nil,
              let parent = Sync.real(base)?.path, let real = Sync.real(d)?.path, real == parent + "/" + name else { return nil }
        return real
    }

    /// V peskovniku drug peskovnik ni mogoč (sandbox_apply: Operation not permitted), zato SwiftPM in Xcode brez svojega.
    /// `runTmp`: zasebna mapa zagona (#24); v njej predpomnilnik SwiftPM (manifesti, kloni; ne ~/Library/Caches, C1, le
    /// branje), pri xcodebuild še paketi (-packageCachePath, -clonedSourcePackagesDirPath) in rezultat (-resultBundlePath;
    /// sicer v DARWIN_USER_TEMP_DIR) in `derivedData` (-derivedDataPath, Scratch). Kar uporabnik poda sam, ostane.
    /// Nastavitve in prstni odtisi (~/Library/org.swift.swiftpm/configuration, security) ostanejo lastnikovi in le za
    /// branje: zrcala in TOFU odtisi paketov veljajo tudi v run (svež --security-path bi preverjanje odtisov izklopil).
    static func withoutNestedSandbox(_ argv: [String], runTmp: String? = nil, derivedData: String? = nil) -> [String] {
        var a = argv
        let cache = runTmp.map { $0 + "/swiftpm-cache" }
        func unless(_ flag: String, _ value: String?) {
            if let value, !a.contains(where: { $0 == flag || $0.hasPrefix(flag + "=") }) { a += [flag, value] }
        }
        switch a.first {
        case "swift" where a.count > 1 && ["build", "test", "run", "package"].contains(a[1]):
            if let cache, !a.contains(where: { $0 == "--cache-path" || $0.hasPrefix("--cache-path=") }) { a.insert(contentsOf: ["--cache-path", cache], at: 2) }
            if !a.contains("--disable-sandbox") { a.insert("--disable-sandbox", at: 2) }
        case "xcodebuild":
            a += ["-IDEPackageSupportDisableManifestSandbox=YES", "ENABLE_USER_SCRIPT_SANDBOXING=NO"]
            // #72: diagnostika nalaganja manifestov (ManifestLoading/*.dia) je v ~/Library/Caches ne glede na
            // -packageCachePath; brez predpomnilnika manifestov je xcodebuild ne piše (paket brez .xcodeproj).
            if runTmp != nil, !a.contains(where: { $0.hasPrefix("-IDEDisablePackageManifestCaching") }) { a.append("-IDEDisablePackageManifestCaching=YES") }
            unless("-resultBundlePath", runTmp.map { $0 + "/xcodebuild.xcresult" })
            unless("-packageCachePath", cache)
            unless("-clonedSourcePackagesDirPath", runTmp.map { $0 + "/SourcePackages" })
            unless("-derivedDataPath", derivedData)
        default: break
        }
        return a
    }

    /// Ukaz v lastni skupini procesov (kill(-pid) ustavi tudi podprocese), stdin /dev/null (ali cev z `input`), druge
    /// datoteke aplikacije zaprte (POSIX_SPAWN_CLOEXEC_DEFAULT). Vrne pid, bralni konec stdout in stderr ter pisalni konec stdin.
    static func spawnGroup(_ exe: String, _ args: [String], dir: URL, env: [String: String], input: Bool = false)
        -> (pid: pid_t, out: FileHandle, err: FileHandle, input: FileHandle?)? {
        var o: [Int32] = [0, 0], e: [Int32] = [0, 0], i: [Int32] = [-1, -1]
        guard pipe(&o) == 0 else { return nil }
        guard pipe(&e) == 0 else { close(o[0]); close(o[1]); return nil }
        guard !input || pipe(&i) == 0 else { for fd in o + e { close(fd) }; return nil }
        for fd in o + e + i where fd >= 0 { _ = fcntl(fd, F_SETFD, FD_CLOEXEC) }  // takoj: drug zagon v aplikaciji jih ne podeduje (dup2 v otroku ga počisti)
        if input { _ = fcntl(i[1], F_SETNOSIGPIPE, 1) }  // EPIPE namesto SIGPIPE, če otrok konča pred branjem
        var fa: posix_spawn_file_actions_t?, at: posix_spawnattr_t?
        posix_spawn_file_actions_init(&fa); posix_spawnattr_init(&at)
        defer { posix_spawn_file_actions_destroy(&fa); posix_spawnattr_destroy(&at); close(o[1]); close(e[1]); if input { close(i[0]) } }
        if input { posix_spawn_file_actions_adddup2(&fa, i[0], 0) } else { posix_spawn_file_actions_addopen(&fa, 0, "/dev/null", O_RDONLY, 0) }
        posix_spawn_file_actions_adddup2(&fa, o[1], 1)
        posix_spawn_file_actions_adddup2(&fa, e[1], 2)
        posix_spawn_file_actions_addchdir_np(&fa, dir.path)
        posix_spawnattr_setflags(&at, Int16(POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_CLOEXEC_DEFAULT))
        posix_spawnattr_setpgroup(&at, 0)
        let argv = ([exe] + args).map { strdup($0) } + [nil], envp = env.map { strdup("\($0.key)=\($0.value)") } + [nil]
        defer { argv.forEach { free($0) }; envp.forEach { free($0) } }
        var pid: pid_t = 0
        guard posix_spawn(&pid, exe, &fa, &at, argv, envp) == 0 else { close(o[0]); close(e[0]); if input { close(i[1]) }; return nil }
        return (pid, FileHandle(fileDescriptor: o[0], closeOnDealloc: true), FileHandle(fileDescriptor: e[0], closeOnDealloc: true),
                input ? FileHandle(fileDescriptor: i[1], closeOnDealloc: true) : nil)
    }

    /// Konec drevesa procesov (kot stopAgentTree v win-run-job): SIGKILL skupini `pgid` (Process in spawnGroup dasta otroku
    /// svojo), vsakemu procesu s pisalnim koncem cevi `pipes` (tudi setsid) in vsakemu procesu tega uporabnika (razen
    /// prehoda) z delovno mapo v `dirs` (klon, runTmp: setsid brez cevi), dokler ni nobenega več, največ `timeout`.
    /// Bralec teh cevi nato dobi EOF. false = drevo še živi: brez finalize/commit, tek je neuspešen.
    @discardableResult
    static func killTree(_ pgid: pid_t, pipes: [FileHandle], dirs: [String] = [], timeout: TimeInterval = 3) -> Bool {
        let group = pgid > 1 && pgid != getpgrp(), end = Date().addingTimeInterval(timeout)
        let roots = dirs.map { Sync.real(URL(fileURLWithPath: $0))?.path ?? $0 }
        while true {
            let left = pipes.flatMap { pipeWriters(of: $0.fileDescriptor) } + (roots.isEmpty ? [] : pids(cwdIn: roots))
            if !(group && Darwin.kill(-pgid, 0) == 0) && left.isEmpty { return true }
            if group { _ = Darwin.kill(-pgid, SIGKILL) }
            for w in left { _ = Darwin.kill(w, SIGKILL) }
            if Date() >= end { return false }
            usleep(20_000)
        }
    }

    /// Procesi tega uporabnika (razen prehoda) z delovno mapo v eni od `roots` (prave poti).
    static func pids(cwdIn roots: [String]) -> [pid_t] {
        let n = proc_listallpids(nil, 0)
        guard n > 0 else { return [] }
        var pids = [pid_t](repeating: 0, count: Int(n) + 64)
        let count = proc_listallpids(&pids, Int32(pids.count * MemoryLayout<pid_t>.size))
        return pids.prefix(max(0, Int(count))).filter { pid in
            guard pid > 1, pid != getpid() else { return false }
            var bsd = proc_bsdinfo(), info = proc_vnodepathinfo()
            guard proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &bsd, Int32(MemoryLayout<proc_bsdinfo>.size)) > 0, bsd.pbi_uid == getuid(),
                  proc_pidinfo(pid, PROC_PIDVNODEPATHINFO, 0, &info, Int32(MemoryLayout<proc_vnodepathinfo>.size)) > 0 else { return false }
            let cwd = withUnsafeBytes(of: info.pvi_cdir.vip_path) { String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self) }
            return roots.contains { cwd == $0 || cwd.hasPrefix($0 + "/") }
        }
    }

    /// #73 (kot Go): besedilo napake, ko drevesa agenta po teku ni bilo mogoče ustaviti.
    static func notStopped(_ rid: String) -> String {
        "its processes did not stop after the run, so the gateway did not take its changes; details are in the gateway log, request " + rid
    }

    /// Drevo agenta po teku ni ustavljeno (killTree false): brez syncBack in brez združitve klona.
    struct TreeAlive: Error { let agent: String }

    /// A timer that guards a kill or a deadline, on a thread of its own: not `DispatchQueue.global().asyncAfter` (#109): under a loaded full run the pool has no free thread for tens of
    /// seconds and the block runs after the process it should have killed has finished. The action runs once after `seconds` unless `cancel()` came first; the thread is named
    /// `minigw.kill-timer` (a test checks that it is not a pool thread).
    final class KillTimer: @unchecked Sendable {
        static let threadName = "minigw.kill-timer"
        private let lock = NSLock()
        private var done = false
        init(after seconds: TimeInterval, _ action: @escaping @Sendable () -> Void) {
            let end = Date().addingTimeInterval(seconds)
            let t = Thread { [self] in
                while !isDone {
                    if Date() >= end { if claim() { action() }; return }
                    usleep(20_000)
                }
            }
            t.name = Self.threadName
            t.start()
        }
        private var isDone: Bool { lock.withLock { done } }
        private func claim() -> Bool { lock.withLock { if done { return false }; done = true; return true } }
        /// True: the action will not run (it had not started). False: it already ran or is running.
        @discardableResult func cancel() -> Bool { claim() }
    }

    /// Prekinitev: SIGTERM skupini `pgid`, po 5 s SIGKILL.
    static func terminateGroup(_ pgid: pid_t) {
        guard pgid > 1, pgid != getpgrp() else { return }
        _ = Darwin.kill(-pgid, SIGTERM)
        Thread { Thread.sleep(forTimeInterval: 5); _ = Darwin.kill(-pgid, SIGKILL) }.start()
    }

    /// Izvršljiva datoteka ukaza: z »/« relativno na mapo (npr. ./mvnw), sicer v PATH.
    static func executable(_ name: String, dir: URL, path: String) -> String? {
        if name.contains("/") {
            let p = name.hasPrefix("/") ? name : dir.appendingPathComponent(name).path
            return FileManager.default.isExecutableFile(atPath: p) ? p : nil
        }
        return path.split(separator: ":").map { "\($0)/\(name)" }.first { FileManager.default.isExecutableFile(atPath: $0) }
    }
}

/// Odprti izzivi native: id → mapa, vsebina označbe, naprava. Vsak izziv velja enkrat in največ 60 s.
/// Označbe so zapisane tudi v `records` (scratch), da jih zagon po sesutju pobriše (cleanupStale).
public actor NativeHub {
    struct Challenge { let dir: URL; let marker: URL; let nonce: String; let owner: String; let expires: Date; let record: URL? }
    private var pending: [String: Challenge] = [:]
    private var running: [String: Int] = [:]
    static let ttl: TimeInterval = 60
    static let perOwner = 4, runsPerDevice = 2

    /// Zapiše označbo v `dir` (kanonična pot, brez povezave nikjer v poti); nil, če ni mogoče ali ima lastnik odprtih preveč.
    func challenge(dir: URL, owner: String, records: URL? = nil) -> (id: String, file: String)? {
        sweep()
        guard pending.values.filter({ $0.owner == owner }).count < Self.perOwner, pending.count < 64 else { return nil }
        let id = Self.random(16), nonce = Self.random(32), name = ".minigw-native-" + id
        let marker = dir.appendingPathComponent(name)
        var record: URL?
        if let records, (try? FileManager.default.createDirectory(at: records, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])) != nil {
            record = records.appendingPathComponent(id)
            guard (try? Data(marker.path.utf8).write(to: record!)) != nil else { return nil }  // najprej zapis, nato označba
        }
        let fd = open(marker.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW_ANY, 0o644)
        let ok = fd >= 0 && Data(nonce.utf8).withUnsafeBytes { write(fd, $0.baseAddress, $0.count) } == nonce.utf8.count
        if fd >= 0 { close(fd) }
        guard ok else {
            if fd >= 0 { unlink(marker.path) }
            if let record { unlink(record.path) }
            return nil
        }
        pending[id] = Challenge(dir: dir, marker: marker, nonce: nonce, owner: owner, expires: Date().addingTimeInterval(Self.ttl), record: record)
        Task { [weak self] in try? await Task.sleep(for: .seconds(Self.ttl)); await self?.sweep() }
        return (id, name)
    }

    /// Dokaz odjemalca → mapa. Izziv druge naprave ostane; svoj se porabi (tudi ob napačnem dokazu), označba se izbriše.
    func verify(id: String, proof: String, owner: String) -> URL? {
        guard let c = pending[id], c.owner == owner else { return nil }
        drop(id)
        let a = Array(proof.utf8), b = Array(c.nonce.utf8)  // v konstantnem času
        guard c.expires > Date(), a.count == b.count, zip(a, b).reduce(0, { $0 | ($1.0 ^ $1.1) }) == 0 else { return nil }
        return c.dir
    }

    /// Izziv, ki ga odjemalec ne bo rešil (zavrnjen run, označba ni vidna): takoj ven, z označbo; le lastnikov.
    func discard(id: String, owner: String) {
        guard let c = pending[id], c.owner == owner else { return }
        drop(id)
    }

    private func drop(_ id: String) {
        guard let c = pending.removeValue(forKey: id) else { return }
        unlink(c.marker.path)
        if let r = c.record { unlink(r.path) }
    }

    private func sweep() { for (id, c) in pending where c.expires <= Date() { drop(id) } }

    /// minigw run: največ `runsPerDevice` hkrati na napravo.
    func startRun(_ device: String) -> Bool {
        guard running[device, default: 0] < Self.runsPerDevice else { return false }
        running[device, default: 0] += 1
        return true
    }
    func endRun(_ device: String) { running[device] = max(0, running[device, default: 1] - 1) }

    /// Ob zagonu aplikacije: označbe prejšnjega zagona (le datoteke z imenom označbe) in njihovi zapisi.
    public static func cleanupStale(_ records: URL) {
        for id in (try? FileManager.default.contentsOfDirectory(atPath: records.path)) ?? [] {
            let r = records.appendingPathComponent(id)
            if let path = try? String(contentsOf: r, encoding: .utf8), Native.validMarker(URL(fileURLWithPath: path).lastPathComponent) {
                unlink(path)
            }
            unlink(r.path)
        }
    }

    /// #24: zasebne začasne mape `minigw run` (<Scratch>/tmp/run-req_<32 hex>), ki jih je pustil sesutje. Le mape s tem
    /// imenom; povezava se ne sledi (removeItem odstrani povezavo, ne cilja; tip iz lstat).
    public static func cleanupRunTemps(_ tmp: URL) {
        let fm = FileManager.default
        for n in (try? fm.contentsOfDirectory(atPath: tmp.path)) ?? []
        where n.range(of: #"^run-req_[0-9a-f]{32}$"#, options: .regularExpression) != nil {
            let p = tmp.appendingPathComponent(n)
            if (try? fm.attributesOfItem(atPath: p.path)[.type] as? FileAttributeType) == .typeDirectory { try? fm.removeItem(at: p) }
        }
        // #72: povezave T in C zagonov (linkRunDirs), ki po odstranitvi map zgoraj kažejo nikamor; le povezave
        for base in [Native.darwinTemp(), Native.darwinTemp(_CS_DARWIN_USER_CACHE_DIR)].compactMap({ $0 }) {
            for n in (try? fm.contentsOfDirectory(atPath: base)) ?? [] where n.hasPrefix(Native.runDirPrefix) {
                var st = stat()
                if stat(base + "/" + n, &st) != 0 { Native.unlinkRunDirs([base + "/" + n]) }
            }
        }
    }

    static func random(_ bytes: Int) -> String {
        SymmetricKey(size: SymmetricKeySize(bitCount: bytes * 8)).withUnsafeBytes { $0.map { String(format: "%02x", $0) }.joined() }
    }
}

extension Router {
    static let natives = NativeHub()

    /// Lastnik izziva in shema: naprava (dokaz Noise) ali »local« za loopback; oddaljen odjemalec brez ključa naprave nima native.
    static func nativeOwner(_ req: HTTPRequest) -> String? { req.device?.id ?? (RouterServer.isLoopback(req.peer) ? "local" : nil) }

    /// DELETE /minigw/native (x-native-id): odjemalec označbe ni videl (ni mapa tega Maca): izziv takoj ven.
    func nativeDiscard(_ req: HTTPRequest) async -> Int {
        if let owner = Self.nativeOwner(req) { await Self.natives.discard(id: req.header("x-native-id") ?? "", owner: owner) }
        return 204
    }

    /// POST /minigw/native {"share", "path"} → {"id", "file"}: označba v preslikani mapi.
    func nativeChallenge(_ req: HTTPRequest, rid: String, writer: ResponseWriter, shares: () -> [String: String] = Native.localShares) async -> Int {
        guard let owner = Self.nativeOwner(req) else {
            return await error(403, "permission_error", "Native mode needs an encrypted connection with a device key (run minigw connect again)", rid: rid, writer: writer)
        }
        guard let b = try? JSONSerialization.jsonObject(with: req.body) as? [String: Any],
              let share = b["share"] as? String, let path = b["path"] as? String else {
            return await error(400, "invalid_request_error", "Body must be JSON with share and path", rid: rid, writer: writer)
        }
        guard let dir = Native.resolve(share: share, path: path, shares: shares(), roots: checkedRoots, scratch: config.scratchURL) else {
            return await error(403, "permission_error",
                               "Native mode: \(share)/\(path) is not a folder of an SMB share in this Mac's allowed folders (Settings → Claude CLI → Allowed folders)",
                               rid: rid, writer: writer)
        }
        guard let c = await Self.natives.challenge(dir: dir, owner: owner, records: config.scratch("tmp").appendingPathComponent("native-markers")) else {
            return await error(503, "api_error", "Native mode: cannot write the check file in the folder (or too many open checks)", rid: rid, writer: writer)
        }
        return await json(200, ["id": c.id, "file": c.file], rid: rid, writer: writer)
    }

    /// POST /minigw/run {"argv": [...]} z dokazom native (x-native-id, x-native-proof): ukaz v mapi na tem Macu.
    /// Odgovor: vrstice »o <base64>« (stdout), »e <base64>« (stderr), »p« (ping), na koncu »x <izhodna koda>«.
    /// Le naprave z vklopljenim »minigw run« in le ukazi s seznama; brez lupine, stdin prazen.
    func runCommand(_ req: HTTPRequest, rid: String, writer: ResponseWriter) async -> Int {
        // Zavrnitev pred preverjanjem: izziv (in označba v mapi) gre takoj ven, ne šele po TTL.
        let challenge = req.header("x-native-id") ?? ""
        guard let d = req.device, config.devices.contains(where: { $0.id == d.id && $0.run }) else {
            if let owner = Self.nativeOwner(req) { await Self.natives.discard(id: challenge, owner: owner) }
            return await error(403, "permission_error",
                               "minigw run is not allowed for this device: allow it in Mini Gateway → Settings → General → minigw run",
                               rid: rid, writer: writer)
        }
        guard let b = try? JSONSerialization.jsonObject(with: req.body) as? [String: Any], let argv = b["argv"] as? [String],
              Native.commandAllowed(argv, list: config.runCommands) else {
            await Self.natives.discard(id: challenge, owner: d.id)
            return await error(403, "permission_error",
                               "minigw run: the command is not in the allowed commands (\(config.runCommands))", rid: rid, writer: writer)
        }
        if let core, let why = RouterConfig.coreLinkProblem(store: core.store) {  // sec-fix F5: like every agent run (syncRun), a command is no way around the core folder's denies
            await Self.natives.discard(id: challenge, owner: d.id)
            return await error(403, "permission_error", "minigw run cannot run: \(why)", rid: rid, writer: writer)
        }
        guard let dir = await Self.natives.verify(id: req.header("x-native-id") ?? "", proof: req.header("x-native-proof") ?? "", owner: d.id) else {
            return await error(403, "permission_error", "minigw run: the folder check failed (the folder is not this Mac's shared folder)", rid: rid, writer: writer)
        }
        // Mapa je lahko po dokazu zamenjana s povezavo (npr. na domačo mapo): znova kanonična in v dovoljenih mapah,
        // profil peskovnika iz dobesedne poti (sandboxProfile zavrne povezave).
        // Zasebna začasna mapa zagona v Scratch (runEnv; ne /var/folders/…, /tmp ali domača mapa); odstrani se po zagonu.
        let runTmp = config.scratch("tmp").appendingPathComponent("run-" + rid, isDirectory: true)
        var keep = false  // #73: drevo ni ustavljeno: mapa, povezavi in zaklep ostanejo do uboja v ozadju
        defer { if !keep { try? FileManager.default.removeItem(at: runTmp) } }
        guard let realTmp = Native.makeRunTmp(runTmp) else {
            return await error(500, "api_error", "minigw run: cannot create its temporary folder in Scratch", rid: rid, writer: writer)
        }
        guard let derived = Native.makeDerivedData(config.scratch("deriveddata"), dir: dir.path) else {
            return await error(500, "api_error", "minigw run: cannot create its DerivedData folder in Scratch", rid: rid, writer: writer)
        }
        guard Sync.real(dir)?.path == dir.path, !Native.homeSecret(dir.path),
              ClaudeCLI.resolveCwd(dir.path, roots: checkedRoots, scratch: config.scratchURL)?.path == dir.path,
              let profile = Native.sandboxProfile(dir: dir.path, network: config.devices.first { $0.id == d.id }?.runNetwork ?? true,
                                                  hidden: RouterConfig.hiddenScratch(config.scratchURL), routerPort: Int(config.port),
                                                  runTmp: realTmp, derivedData: derived) else {
            return await error(403, "permission_error", "minigw run: the folder or a build cache folder (~/.m2, ~/.swiftpm …) is a link or not allowed", rid: rid, writer: writer)
        }
        guard await Self.natives.startRun(d.id) else {
            return await error(429, "rate_limit_error", "minigw run: this device already runs \(NativeHub.runsPerDevice) commands", rid: rid, writer: writer)
        }
        defer { Task { await Self.natives.endRun(d.id) } }
        // Zaklep pisanja mape (kot agenti v mapi sami): gradnja ne teče hkrati s pisočim agentom v isti mapi.
        let lock = "run-" + rid
        guard await Self.shares.waitWriter(ShareHub.writerKey(scope: "", path: dir.path), folder: dir.path, writes: true, run: lock) else {
            return await error(409, "invalid_request_error", "minigw run: another agent or build is still changing \(dir.path); try again when it has finished",
                               rid: rid, writer: writer)
        }
        defer { if !keep { Task { await Self.shares.releaseWriter(run: lock) } } }
        // #72: T in C zagona v Scratch (povezavi); brez obeh se ne zažene.
        let suffix = Native.runDirPrefix + rid.filter { $0 != "/" }
        guard let links = Native.linkRunDirs(realTmp, suffix: suffix) else {
            return await error(500, "api_error", "minigw run: cannot link its temporary folders in Scratch", rid: rid, writer: writer)
        }
        defer { if !keep { Native.unlinkRunDirs(links) } }
        let env = Native.runEnv(AgentEnv.environment(owner: AgentEnv.names(config.agentEnv)), runTmp: runTmp, suffix: suffix)  // #125: the allowlist
        guard let exe = Native.executable(argv[0], dir: dir, path: env["PATH"]!) else {
            return await error(404, "not_found_error", "minigw run: \(argv[0]) not found on the gateway", rid: rid, writer: writer)
        }
        let args = Array(Native.withoutNestedSandbox(argv, runTmp: realTmp, derivedData: derived).dropFirst())
        let tempDirs = [dir.path, realTmp, derived], copies = await offPool { Native.saveCopies(dirs: tempDirs) }, runStart = Date()  // #72: posnetek pred zagonom; offPool: it lists the temp folders (a big folder takes seconds) and the pool must stay free for the router
        let crash = CrashGuard(dir: config.scratch("tmp")), cmd = crash.wrap("/usr/bin/sandbox-exec", ["-p", profile, exe] + args)  // #195: under the crash guard
        guard let (pid, out, err, _) = Native.spawnGroup(cmd.exe, cmd.args, dir: dir, env: env) else {
            return await self.error(500, "api_error", "minigw run: cannot start \(argv[0])", rid: rid, writer: writer)
        }
        let (frames, written, closeFrames) = Self.frames([("o", out), ("e", err)])
        // Skupina procesov: ob prekinitvi SIGTERM, po 5 s SIGKILL. Po koncu glavnega procesa in 2 s: SIGKILL skupini in
        // vsakemu procesu s pisalnim koncem cevi (tudi setsid), nato se tok zapre, tudi če cev še kdo drži.
        // ponytail: pid skupine je lahko po izhodu znova dodeljen; ob 2–5 s in zaporednih pid je tveganje zanemarljivo.
        // #73 N2: začasna mapa, povezavi in zaklep pisanja šele po uboju skupine (`stopped`) in kopijah shranjevanja (`gone`).
        let exit = ExitWaiter(), gone = ExitWaiter()  // en čakalec
        Thread {
            var st: Int32 = 0
            while waitpid(pid, &st, 0) == -1 && errno == EINTR {}
            exit.done(st & 0x7f == 0 ? (st >> 8) & 0xff : 128 + (st & 0x7f))
            // #109: spanje v tej niti, ne DispatchQueue.global().asyncAfter: pod obremenitvijo se tam bloki zakasnijo za
            // desetine sekund, uboj skupine in zaprtje toka pa zamudita.
            Thread.sleep(forTimeInterval: 2)
            Native.killTree(pid, pipes: [out, err], dirs: [realTmp])
            Thread.sleep(forTimeInterval: 1)
            closeFrames()
            // #72: po uboju skupine in ko so tudi zadnje mape umirjene (`settled`)
            Thread.sleep(forTimeInterval: 1.5)
            Native.removeSaveCopies(after: Native.saveCopies(dirs: tempDirs), before: copies, since: runStart)
            gone.done(0)
        }.start()
        @Sendable func stop() { Native.terminateGroup(pid) }
        Self.log.info("\(rid, privacy: .public) run start device=\(d.name, privacy: .public) folder=\(dir.path, privacy: .private) argv=\(argv.joined(separator: " "), privacy: .private)")
        @Sendable func killed() async -> Bool { await offPool { Native.killTree(pid, pipes: [out, err], dirs: [realTmp]) } }
        var code: Int32 = -1, stopped: Bool?
        await withTaskCancellationHandler {
            do {
                try await writer.write(HTTPResponse.head(status: 200, headers: [("Content-Type", "text/plain"), ("X-Content-Type-Options", "nosniff"), ("Cache-Control", "no-cache"), ("request-id", rid)]))
                for await f in frames { try await writer.write(f.data); if f.counted { written() } }  // en pisec
                code = await exit.wait()
                stopped = await killed()  // cevi so zaprte: ostanki skupine takoj
                let found = crash.finish(rid: rid, agent: "minigw run")  // #195: the caller reads these on stderr
                for line in [found.note, found.breaker].compactMap({ $0 }) {
                    try await writer.write(Data("e \(Data("minigw run: \(line)\n".utf8).base64EncodedString())\n".utf8))
                }
                if found.breaker != nil, code == 0 { code = 1 }
                if stopped == false {
                    let msg = "minigw run: processes of this run did not stop; see the gateway log, request \(rid)\n"
                    try await writer.write(Data("e \(Data(msg.utf8).base64EncodedString())\n".utf8))
                    if code == 0 { code = 1 }
                }
                try await writer.write(Data("x \(code)\n".utf8))
            } catch {
                stop()  // odjemalec je odšel
            }
        } onCancel: { stop() }
        if code < 0 { code = await exit.wait() }
        if stopped == nil { stopped = await killed() }
        _ = crash.finish(rid: rid, agent: "minigw run")  // logs what the guard found when the client left early; removes its file
        _ = await gone.wait()
        if stopped == false {  // ponytail: poskuša, dokler drevesa ni; zaklep mape ostane do tedaj
            Self.log.error("\(rid, privacy: .public) run: processes of the command could not be stopped; the folder stays locked until they are gone")
            keep = true
            Task.detached {
                while !(await killed()) { try? await Task.sleep(for: .seconds(5)) }
                Native.unlinkRunDirs(links)
                try? FileManager.default.removeItem(at: runTmp)
                await Self.shares.releaseWriter(run: lock)
                Self.log.info("\(rid, privacy: .public) run: its processes are gone, the folder is unlocked")
            }
        } else {
            Native.unlinkRunDirs(links)
            try? FileManager.default.removeItem(at: runTmp)  // zaklep pisanja (defer) šele za tem
        }
        Self.log.info("\(rid, privacy: .public) run end device=\(d.name, privacy: .public) exit=\(code)")
        return 200
    }
}

extension Router {
    /// Vrstice »<oznaka> <base64>« iz cevi do EOF vseh (ali `close()`), vmes »p« vsakih 15 s (gradnja lahko dolgo molči).
    /// Največ `limit` kosov čaka na pisanje: bralec nato počaka (gradnja se upočasni, pomnilnik ne raste).
    /// `written()` po vsakem zapisanem kosu s `counted`; `close()` konča bralce (poll, največ 0,5 s) in tok.
    static func frames(_ pipes: [(String, FileHandle)], limit: Int = 64)
        -> (AsyncStream<(data: Data, counted: Bool)>, written: @Sendable () -> Void, close: @Sendable () -> Void) {
        let room = DispatchSemaphore(value: limit), gone = Once()
        let stream = AsyncStream<(data: Data, counted: Bool)> { k in
            k.onTermination = { _ in _ = gone.claim() }
            let open = DispatchGroup()
            for (tag, h) in pipes {
                open.enter()
                Thread {
                    defer { open.leave() }
                    var buf = [UInt8](repeating: 0, count: 1 << 16)
                    var p = pollfd(fd: h.fileDescriptor, events: Int16(POLLIN), revents: 0)
                    while !gone.claimed {
                        let r = poll(&p, 1, 500)
                        if r == 0 || (r < 0 && errno == EINTR) { continue }
                        let n = r < 0 ? -1 : Sock.retry { read(h.fileDescriptor, &buf, buf.count) }
                        if n <= 0 { return }  // EOF ali napaka
                        while room.wait(timeout: .now() + 0.5) == .timedOut { if gone.claimed { return } }
                        k.yield((Data("\(tag) \(Data(buf[0..<n]).base64EncodedString())\n".utf8), true))
                    }
                }.start()
            }
            open.notify(queue: .global()) { k.finish() }
            Task {
                while true {
                    try? await Task.sleep(for: .seconds(15))
                    if case .terminated = k.yield((Data("p\n".utf8), false)) { return }
                }
            }
        }
        return (stream, { room.signal() }, { _ = gone.claim() })
    }
}
