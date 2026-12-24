import CryptoKit
import Foundation

/// Sinhronizacija mape (minigw --minigw-work=sync): agent dela v kopiji na routerju namesto v priklopu.
/// Pred agentom minigw pošlje manifest in datoteke, ki jih router nima; po agentu prevzame spremembe kopije.
/// Isto kodo uporabljata router in minigw za macOS; odjemalec Go (client/sync.go) dela enako.
public enum Sync {
    public struct Entry: Codable, Sendable, Equatable {
        public var path: String    // relativna, z »/«
        public var size: Int64
        public var mtime: Int64    // ms; obe strani nastavita enak čas → ni ponovnega zgoščevanja
        public var sha256: String
        public var exec: Bool      // izvršljiva (bit x lastnika)
        public init(path: String, size: Int64, mtime: Int64, sha256: String, exec: Bool = false) {
            self.path = path; self.size = size; self.mtime = mtime; self.sha256 = sha256; self.exec = exec
        }
    }

    /// Spremembe kopije po agentu (router → odjemalec).
    public struct Changes: Codable, Sendable {
        public var changed: [Entry] = []
        public var deleted: [String] = []
        public var skipped: [String] = []  // večje od maxFile
        /// sha256 različice, iz katere je agent začel, za vsako spremenjeno in izbrisano pot (ni ključa = datoteke ni bilo).
        /// Odjemalec piše ali briše le, če ima še to različico. nil = starejši router → stanje odjemalca ob prenosu.
        public var base: [String: String]?
        public init(changed: [Entry] = [], deleted: [String] = [], skipped: [String] = [], base: [String: String]? = nil) {
            self.changed = changed; self.deleted = deleted; self.skipped = skipped; self.base = base
        }
    }

    /// Cela datoteka gre v eni zahtevi; router sprejme telo do 64 MB.
    public static let maxFile = Int64(HTTPParser.maxBody)
    /// Nikoli se ne sinhronizira (poleg .gitignore): git, izhod gradnje, smeti macOS, spori.
    public static let defaultIgnore = [".git/", "target/", ".build/", "node_modules/", "build/", "dist/", "DerivedData/",
                                       ".DS_Store", "._*", "*.minigw-conflict", "*.minigw-conflict-*"]

    /// How many <name>.minigw-conflict[-N] copies one file may have before its sync is refused (L5).
    static let maxConflictCopies = 99
    static func conflictName(_ path: String, _ n: Int) -> String { n <= 1 ? path + ".minigw-conflict" : path + ".minigw-conflict-\(n)" }

    /// Pravila .gitignore v korenu (podmnožica): ime, `dir/`, vzorci fnmatch (`*.ext`), `/` na začetku ali v sredini = od korena.
    /// ponytail: brez `!`, `**` in .gitignore v podmapah; dodaj, ko bo treba.
    public struct Ignore: Sendable {
        struct Rule: Sendable { let pattern: String; let dirOnly: Bool; let anchored: Bool }
        let rules: [Rule]

        public init(gitignore: String) {
            rules = (Sync.defaultIgnore + gitignore.split(whereSeparator: \.isNewline).map(String.init)).compactMap { line in
                var p = line.trimmingCharacters(in: .whitespaces)
                guard !p.isEmpty, !p.hasPrefix("#"), !p.hasPrefix("!") else { return nil }
                let dirOnly = p.hasSuffix("/")
                if dirOnly { p.removeLast() }
                let anchored = p.contains("/")
                if p.hasPrefix("/") { p.removeFirst() }
                return p.isEmpty ? nil : Rule(pattern: p, dirOnly: dirOnly, anchored: anchored)
            }
        }

        /// Le navadna datoteka do 1 MB (ne FIFO ali naprava); sicer kot brez .gitignore. `follow`: mapa uporabnika,
        /// .gitignore je lahko povezava (dotfiles); router (kopija, klon) povezavi ne sledi.
        public init(root: URL, follow: Bool) {
            self.init(gitignore: Sync.read(root.appendingPathComponent(".gitignore"), max: 1 << 20, flags: follow ? 0 : O_NOFOLLOW)
                .map { String(decoding: $0, as: UTF8.self) } ?? "")
        }

        public func ignored(_ rel: String, isDir: Bool) -> Bool {
            let name = String(rel.split(separator: "/").last ?? "")
            return rules.contains { r in
                // APFS je brez razlike v velikih črkah → tudi pravila
                (!r.dirOnly || isDir) && fnmatch(r.pattern, r.anchored ? rel : name, (r.anchored ? FNM_PATHNAME : 0) | FNM_CASEFOLD) == 0
            }
        }

        /// Pot ali katera koli njena nadrejena mapa je prezrta.
        public func covers(_ rel: String) -> Bool {
            let comps = rel.split(separator: "/").map(String.init)
            return comps.indices.contains { ignored(comps[...$0].joined(separator: "/"), isDir: $0 < comps.count - 1) }
        }
    }

    /// Ime, kot ga vidi datotečni sistem brez razlike v črkah (Windows odreže končne pike in presledke: ».GIT.« = ».git«).
    /// N5 (kot Go hfsIgnorable): kodne točke, ki jih HFS+ pri primerjavi imen prezre.
    static func hfsIgnorable(_ u: Unicode.Scalar) -> Bool {
        (0x200C...0x200F).contains(u.value) || (0x202A...0x202E).contains(u.value) || (0x206A...0x206F).contains(u.value) || u.value == 0xFEFF
    }

    static func normName(_ c: String) -> String {
        // upper→lower preslika ſ, ı, K (Kelvin) v ASCII; »git~1« je kratko 8.3 ime ».git« na Windows.
        // ponytail: ime, ne kanonična pot; ob simlinkanem staršu preveri kanonično pot (issue v Gitei).
        // N5: znaki, ki jih HFS+ pri primerjavi prezre (».g\u{200C}it« je ».git«)
        var n = String(String.UnicodeScalarView(c.unicodeScalars.filter { !Sync.hfsIgnorable($0) })).uppercased().lowercased()
        while n.hasSuffix(".") || n.hasSuffix(" ") { n.removeLast() }
        return n.range(of: #"^git~[0-9]+$"#, options: .regularExpression) != nil ? ".git" : n
    }

    /// Pot vsebuje ».git« v kateri koli obliki: nikoli v kopiji ali iz nje.
    public static func isGitPath(_ rel: String) -> Bool { rel.split(separator: "/").contains { normName(String($0)) == ".git" } }

    /// Pot, ki je prevzem nikoli ne zapiše ali izbriše: git, hooki gita (.husky, .githooks), .claude/{hooks,commands,
    /// agents,skills} in nastavitve, ki zaganjajo ukaze (.claude/settings*.json, .vscode/tasks.json, .envrc).
    /// Isti seznam velja za WebDAV (M1, kot Go protectedPath). `git`: direct mode (WebDAV), where git's own data is
    /// writable (gitDirWritable); everything outside .git is judged as before (kot Go protectedPathFor).
    public static func isProtected(_ rel: String, git: Bool = false) -> Bool {
        let raw = rel.split(separator: "/", omittingEmptySubsequences: false).map(String.init)
        let c = raw.map { normName($0) }
        let gi = git && c.first == ".git" ? 0 : nil  // only the share's own git directory: a nested repository's .git stays refused as before #112 (the watch audits one repository)
        let end = gi ?? c.count  // before it the general rules; the rest is inside a git directory
        let last = c.last ?? "", parent = c.count > 1 ? c[c.count - 2] : ""
        let run: Set<String> = ["hooks", "commands", "agents", "skills"]
        if c.prefix(end).contains(where: { $0 == ".husky" || $0 == ".githooks" || $0 == ".git" })
            || zip(c.prefix(end), c.prefix(end).dropFirst()).contains(where: { $0 == ".claude" && run.contains($1) }) {
            return true
        }
        if let gi { return !gitDirWritable(Array(c[(gi + 1)...])) }
        return last == ".envrc" || (parent == ".vscode" && last == "tasks.json")
            || (parent == ".claude" && last.hasPrefix("settings") && last.hasSuffix(".json"))
    }

    /// The path `c` inside a git directory (the components after ".git", normName'd = lower case) that direct mode lets
    /// the agent write (kot Go gitDirWritable; client/testdata/gitguard.json is asserted by both). A list of what is
    /// allowed: a name git adds later stays refused. Refused on purpose: config, config.worktree, hooks/, info/, commondir,
    /// gitdir, shallow, grafts, worktrees/, objects/info/alternates and http-alternates, rebase-merge/, rebase-apply/,
    /// sequencer/ (an `exec` line in git-rebase-todo runs when the owner continues the rebase), modules/ (a commit inside a submodule or a nested clone: the git watch audits the share root's repository only), remotes/, branches/, refs/replace/ (and its log) and
    /// their .lock files. The folders refs, logs, objects and modules themselves cannot be removed or renamed.
    public static func gitDirWritable(_ c: [String]) -> Bool {
        guard let first = c.first, !c.contains(where: { $0 == ".git" || $0 == "." || $0 == ".." || $0.isEmpty }) else { return false }
        switch first {
        case "refs", "logs":
            // a ref named `-x` could be read as an option by the owner's script; refs/replace (and its log) swaps the content of an object for another one wherever git reads
            // it: no commit, branch, tag or stash needs it, so the agent does not write it (a replacement ref in packed-refs is the watch's)
            return c.count > 1 && !c.dropFirst().contains { $0.hasPrefix("-") } && !(c[1] == "replace" || first == "logs" && c.count > 2 && c[1] == "refs" && c[2] == "replace")
        case "objects": return objectsWritable(Array(c.dropFirst()))
        case "modules": return false  // a submodule's git directory (a commit inside a submodule): the watch audits the root repository only, so these stay refused
        default: return c.count == 1 && gitFile(first)
        }
    }

    /// `.git/objects/<xx>` and `.git/objects/pack` (also in a submodule's git folder): the folders git fills; their files are writable and deletable, the folders
    /// themselves are not removed or replaced (DELETE or MOVE of one would destroy repository data in one request).
    public static func isGitFolderRoot(_ rel: String) -> Bool {
        let c = rel.split(separator: "/").map { normName(String($0)) }
        let n = c.count
        return n >= 3 && c[n - 2] == "objects" && (c[n - 1] == "pack" || c[n - 1].count == 2 && c[n - 1].allSatisfy { $0.isHexDigit && !$0.isUppercase }) && c[..<(n - 2)].contains(".git")
    }

    /// The files git writes in its directory for add, commit, branch, checkout, stash, tag and merge of local branches
    /// (and their .lock files); index.* is the temporary index of stash, next-index-* of commit with paths.
    static func gitFile(_ n: String) -> Bool {
        n.range(of: #"^(index(\.[a-z0-9._-]+)?|sharedindex\.[0-9a-f]+|next-index-[0-9]+|head|orig_head|fetch_head|merge_head|merge_msg|merge_mode|merge_rr|auto_merge|commit_editmsg|cherry_pick_head|revert_head|squash_msg|tag_editmsg|packed-refs|gc\.pid)(\.lock)?$"#, options: .regularExpression) != nil
    }

    static func objectsWritable(_ c: [String]) -> Bool {
        guard let first = c.first else { return false }
        if first.count == 2 && first.allSatisfy({ $0.isHexDigit && !$0.isUppercase }) || first == "pack" { return c.count <= 2 }  // objects/ab/<object>, objects/pack/<pack file>
        if first == "info" {  // only the commit graph and the pack list: never alternates or http-alternates
            return c.count > 1 && c[1].hasPrefix("commit-graph") && (c[1] == "commit-graphs" || c.count == 2) || c.count == 2 && c[1] == "packs"
        }
        if first.range(of: #"^tmp_objdir-[a-z]+(-[a-z]+)*-[a-z0-9]{6}$"#, options: .regularExpression) != nil {  // git 2.98: objects/tmp_objdir-<purpose>-XXXXXX/{ab,pack}/<file>, migrated into objects/ and removed; never anything else in it
            let hexOrPack: (String) -> Bool = { $0 == "pack" || $0.count == 2 && $0.allSatisfy { $0.isHexDigit && !$0.isUppercase } }
            return c.count == 1 || c.count == 2 && (c[1].hasPrefix("tmp_obj_") || hexOrPack(c[1])) || c.count == 3 && hexOrPack(c[1])
        }
        return c.count == 1 && first.hasPrefix("tmp_obj_")
    }

    /// Posel routerja za minigw (router ni zaupanja vreden): SYNC-* le v načinu sync, SYNC-PULL nikoli pri --minigw-ro,
    /// WebDAV le v načinu direct (pisanje ne pri --minigw-ro).
    /// Posel routerja v minigw. worktree: le WORKTREE-PUSH (posnetek k routerju) in WORKTREE-PULL (veja agenta kot ref);
    /// native: nič razen opombe; sync, direct: jobAllowed, brez WORKTREE-*. WORKTREE-NOTE v vsakem načinu (le izpis;
    /// native z git: veja (ne)dostavljena; #45 sync, direct: agent je le bral). nil = zavrne (403).
    public enum ClientJob { case note, worktreePush, worktreePull, syncPush, syncPull, webDAV }
    public static func clientJob(_ method: String, kind: String, readOnly: Bool, write: Bool) -> ClientJob? {
        if method == "WORKTREE-NOTE" { return .note }
        switch kind {
        case "worktree": return method == "WORKTREE-PUSH" ? .worktreePush : method == "WORKTREE-PULL" ? .worktreePull : nil
        case "native", "native-direct": return nil
        default:
            guard !method.hasPrefix("WORKTREE-"), jobAllowed(method, sync: kind == "sync", readOnly: readOnly, write: write) else { return nil }
            return method == "SYNC-PUSH" ? .syncPush : method == "SYNC-PULL" ? .syncPull : .webDAV
        }
    }

    public static func jobAllowed(_ method: String, sync: Bool, readOnly: Bool, write: Bool) -> Bool {
        if method.hasPrefix("SYNC-") { return sync && (method == "SYNC-PUSH" || (method == "SYNC-PULL" && !readOnly)) }
        return !sync && !(readOnly && write)
    }

    /// Datoteke pod `root` brez prezrtih in simbolnih povezav. Zgoščuje le, kar ima drugo velikost ali čas kot v `previous`.
    /// `trusted`: mapa uporabnika (odjemalec); sicer kopija ali klon routerja, kjer ne sledi povezavam nikjer v poti.
    public static func scan(_ root: URL, previous: [String: Entry] = [:], trusted: Bool = false) -> (files: [String: Entry], skipped: [String]) {
        let root = trusted ? root : real(root) ?? root
        let ignore = Ignore(root: root, follow: trusted)
        // Odjemalec: vse prek odprtega korena, da starš, zamenjan s povezavo med pregledom, ne vodi iz mape (#107).
        let rt = trusted ? ShareRoot(root) : nil
        if trusted && rt == nil { return ([:], []) }
        var files: [String: Entry] = [:], skipped: [String] = []
        func walk(_ dir: URL, _ rel: String, _ fs: String) {
            let names = rt != nil ? rt!.list(fs) : list(dir)
            for name in (names ?? []).sorted() {
                // #3: ime v manifestu je NFC (Windows, Linux); datoteka ostane pod svojim imenom (APFS najde obe obliki).
                let key = name.precomposedStringWithCanonicalMapping
                let r = rel.isEmpty ? key : rel + "/" + key, url = dir.appendingPathComponent(name)
                let f = fs == "." ? name : fs + "/" + name
                if normName(name) == ".git" { continue }  // tudi ».GIT«
                let type: mode_t, size: Int64  // ne sledi povezavam
                if let rt {
                    guard let st = rt.lstat(f) else { continue }
                    (type, size) = (st.st_mode & S_IFMT, Int64(st.st_size))
                } else {
                    guard let a = try? FileManager.default.attributesOfItem(atPath: url.path) else { continue }
                    let t = a[.type] as? FileAttributeType
                    (type, size) = (t == .typeDirectory ? S_IFDIR : t == .typeRegular ? S_IFREG : 0, (a[.size] as? NSNumber)?.int64Value ?? 0)
                }
                switch type {
                case S_IFDIR:
                    if !ignore.ignored(r, isDir: true) { walk(url, r, f) }
                case S_IFREG:
                    guard !ignore.ignored(r, isDir: false) else { continue }
                    if size > maxFile { skipped.append(r); continue }
                    let e = rt != nil ? entry(rt!, f, path: r, previous: previous[r]) : entry(url, path: r, previous: previous[r], flags: O_NOFOLLOW_ANY)
                    if let e { files[r] = e }
                default:
                    continue
                }
            }
        }
        walk(root, "", ".")
        return (files, skipped)
    }

    /// Top-level entries that only the root .gitignore (not the built-in list) leaves out of the sync, sorted.
    public static func gitignoreHidden(_ root: URL) -> [String] {
        let user = Ignore(root: root, follow: true), builtin = Ignore(gitignore: "")
        return ((try? FileManager.default.contentsOfDirectory(atPath: root.path)) ?? []).filter { name in
            guard normName(name) != ".git" else { return false }
            var isDir: ObjCBool = false
            FileManager.default.fileExists(atPath: root.appendingPathComponent(name).path, isDirectory: &isDir)
            return user.ignored(name, isDir: isDir.boolValue) && !builtin.ignored(name, isDir: isDir.boolValue)
        }.sorted()
    }

    /// The one stderr line (first time in a run) about what the root .gitignore kept out of the copy; nil when nothing.
    public static func gitignoreNotice(_ names: [String]) -> String? {
        guard !names.isEmpty else { return nil }
        return "sync: not copied because .gitignore lists them: " + names.prefix(5).joined(separator: ", ") + (names.count > 5 ? ", …" : "")
            + " (use direct mode or put what the agent needs in the prompt)"
    }

    /// #1, #9: največ datotek in bajtov na kopijo (manifest odjemalca); nil = v mejah, sicer sporočilo.
    static let maxFiles = 100_000, maxBytes: Int64 = 8 << 30
    static func overQuota(_ files: [Entry]) -> String? {
        let bytes = files.reduce(Int64(0)) { $0 + max(0, $1.size) }
        guard files.count > maxFiles || bytes > maxBytes else { return nil }
        return "The folder is too large to sync (\(files.count) files, \(bytes >> 20) MB; the limit is \(maxFiles) files and \(maxBytes >> 30) GB): "
            + "add build output and large data to .gitignore, or use a smaller folder"
    }

    /// M2: nova kopija (sync/<naprava>/<mapa>) bi presegla maxCopies; obstoječa sme vedno naprej.
    static let maxCopies = 32
    static func tooManyCopies(_ copy: URL) -> Bool {
        let fm = FileManager.default
        if (try? fm.attributesOfItem(atPath: copy.path)) != nil { return false }
        let items = (try? fm.contentsOfDirectory(at: copy.deletingLastPathComponent(), includingPropertiesForKeys: [.isDirectoryKey])) ?? []
        // only real copy IDs count: a leftover "<id>.removing-<ns>" of a crashed removal is not a copy
        return items.filter { ShareHub.validSyncCopyID($0.lastPathComponent) && (try? $0.resourceValues(forKeys: [.isDirectoryKey]).isDirectory) == true }.count >= maxCopies
    }

    /// #2: poti, ki se razlikujejo le v velikih črkah (A.txt in a.txt): na routerju brez razlikovanja črk bi bile ena
    /// datoteka, zato ne gredo nikamor.
    public static func caseCollisions(_ paths: Set<String>) -> [String] {
        Dictionary(grouping: paths, by: { $0.lowercased() }).values.filter { $0.count > 1 }.flatMap { $0 }.sorted()
    }

    /// #23: imena v mapi kopije ali klona, odprte z O_NOFOLLOW_ANY: mapa, ki jo ostanek agenta po razvrstitvi zamenja s
    /// povezavo (npr. na domačo mapo), se ne odpre, zato se ne izpiše drevo zunaj korena.
    static func list(_ dir: URL) -> [String]? {
        let fd = open(dir.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC)
        guard fd >= 0 else { return nil }
        guard let d = fdopendir(fd) else { close(fd); return nil }
        defer { closedir(d) }
        var out: [String] = []
        while let e = readdir(d) {
            let name = withUnsafeBytes(of: e.pointee.d_name) { String(decoding: $0.prefix(Int(e.pointee.d_namlen)), as: UTF8.self) }
            if name != "." && name != ".." { out.append(name) }
        }
        return out
    }

    /// Ena datoteka; nil, če ne obstaja ali ni navadna datoteka.
    static func entry(_ url: URL, path: String, previous: Entry?, flags: Int32 = O_NOFOLLOW) -> Entry? {
        guard let a = try? FileManager.default.attributesOfItem(atPath: url.path), a[.type] as? FileAttributeType == .typeRegular
        else { return nil }
        let size = (a[.size] as? NSNumber)?.int64Value ?? 0
        let mtime = Int64((((a[.modificationDate] as? Date)?.timeIntervalSince1970 ?? 0) * 1000).rounded())
        let exec = ((a[.posixPermissions] as? NSNumber)?.intValue ?? 0) & 0o100 != 0
        if var p = previous, p.size == size, p.mtime == mtime { p.path = path; p.exec = exec; return p }
        guard let f = openRegular(url, flags: flags) else { return nil }
        var h = SHA256()
        while let d = try? f.read(upToCount: 1 << 20), !d.isEmpty { h.update(data: d) }
        return Entry(path: path, size: size, mtime: mtime, sha256: hex(h.finalize()), exec: exec)
    }

    /// Kot `entry(url)`, prek odprtega korena: povezava kjerkoli v poti ni datoteka, vmes zamenjana datoteka tudi ne (#107).
    static func entry(_ rt: ShareRoot, _ rel: String, path: String, previous: Entry?) -> Entry? {
        guard let st = rt.lstat(rel), st.st_mode & S_IFMT == S_IFREG else { return nil }
        let size = Int64(st.st_size)
        let mtime = Int64(((Double(st.st_mtimespec.tv_sec) + Double(st.st_mtimespec.tv_nsec) / 1e9) * 1000).rounded())
        let exec = st.st_mode & 0o100 != 0
        if var p = previous, p.size == size, p.mtime == mtime { p.path = path; p.exec = exec; return p }
        guard let fd = rt.openRead(rel) else { return nil }
        defer { close(fd) }
        var now = stat()
        guard fstat(fd, &now) == 0, now.st_dev == st.st_dev, now.st_ino == st.st_ino else { return nil }
        var h = SHA256(), buf = [UInt8](repeating: 0, count: 1 << 20)
        while true {
            let r = Darwin.read(fd, &buf, buf.count)
            if r < 0 { return nil }  // bralna napaka: ne zgoščujemo dela vsebine
            if r == 0 { break }
            buf.withUnsafeBytes { h.update(bufferPointer: UnsafeRawBufferPointer(rebasing: $0.prefix(r))) }
        }
        return Entry(path: path, size: size, mtime: mtime, sha256: hex(h.finalize()), exec: exec)
    }

    /// Odjemalec: vsebina navadne datoteke `rel` v mapi `root` do maxFile prek odprtega korena (nikoli prek povezave); nil = ni.
    public static func readShared(_ root: URL, _ rel: String) -> Data? {
        ShareRoot(root)?.readAll(rel, max: Int(maxFile))
    }

    /// Navadna datoteka, odprta brez čakanja na FIFO; `flags`: O_NOFOLLOW (zadnji del), O_NOFOLLOW_ANY (nikjer v poti,
    /// pot mora biti kanonična) ali 0 (sledi).
    static func openRegular(_ url: URL, flags: Int32 = O_NOFOLLOW) -> FileHandle? {
        let fd = Darwin.open(url.path, O_RDONLY | O_NONBLOCK | flags)
        guard fd >= 0 else { return nil }
        let f = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        var st = stat()
        return fstat(fd, &st) == 0 && st.st_mode & S_IFMT == S_IFREG ? f : nil
    }

    /// Kanonična pot (realpath); resolvingSymlinksInPath odreže »/private« in pusti povezavo »/var«.
    public static func real(_ url: URL) -> URL? {
        guard let p = realpath(url.path, nil) else { return nil }
        defer { free(p) }
        return URL(fileURLWithPath: String(cString: p))
    }

    /// #83 (kot realPath v Go): kanonična pot; za pot, ki je še ni, prek najbližje obstoječe nadrejene mape. nil, ko
    /// pot (ali nadrejena) obstaja, a je ni mogoče razrešiti (visoča povezava, dostop zavrnjen): varovala zavrnejo.
    public static func realResolving(_ url: URL) -> URL? {
        var p = url.standardizedFileURL.path, rest: [String] = []
        while true {
            if let r = realpath(p, nil) {
                defer { free(r) }
                return rest.reversed().reduce(URL(fileURLWithPath: String(cString: r))) { $0.appendingPathComponent($1) }
            }
            var st = stat()
            guard lstat(p, &st) != 0, errno == ENOENT else { return nil }
            let parent = (p as NSString).deletingLastPathComponent
            if parent == p || parent.isEmpty { return nil }
            rest.append((p as NSString).lastPathComponent)
            p = parent
        }
    }

    /// Vsebina navadne datoteke (glej openRegular); nil, če je večja od `max`.
    static func read(_ url: URL, max: Int, flags: Int32 = O_NOFOLLOW) -> Data? {
        guard let f = openRegular(url, flags: flags), let d = try? f.read(upToCount: max + 1) ?? Data(), d.count <= max else { return nil }
        return d
    }

    public static func sha256(_ d: Data) -> String { hex(SHA256.hash(data: d)) }
    static func hex(_ d: SHA256.Digest) -> String { d.map { String(format: "%02x", $0) }.joined() }

    /// Stabilno ime kopije za mapo odjemalca.
    public static func folderID(_ cwd: String) -> String { String(sha256(Data(cwd.utf8)).prefix(16)) }

    /// Pot v glavi x-sync-path.
    public static func encode(_ path: String) -> String { path.addingPercentEncoding(withAllowedCharacters: .alphanumerics) ?? "" }

    /// Relativna pot druge strani → datoteka pod `root`; nil za »..«, absolutno pot, »\«, prazne dele ali pobeg prek povezave.
    public static func resolve(_ rel: String, root: URL) -> URL? {
        let comps = rel.split(separator: "/", omittingEmptySubsequences: false).map(String.init)
        guard !comps.contains(where: { $0.isEmpty || $0 == "." || $0 == ".." || $0.contains("\\") || $0.contains("\0") })
        else { return nil }
        let root = root.resolvingSymlinksInPath().standardizedFileURL
        return WebDAV.resolve("/" + comps.map(encode).joined(separator: "/"), prefix: "", root: root)?.0
    }

    /// #11: zaščita tudi za kanonično pot (povezava hooks → .git/hooks): kanonična pot najglobljega obstoječega prednika
    /// z manjkajočim koncem, relativno na kanonični koren; nečitljiva pot ali pot zunaj korena = zaščitena.
    static func protectedCanonical(_ url: URL, root: URL, git: Bool = false) -> Bool {
        guard let rooted = ShareRoot(root) else { return true }
        // Sync may return the canonical name while root still uses a system link such as /var.
        guard let parts = rooted.inside(url.standardizedFileURL.path) else { return true }
        let rel = ShareRoot.join(parts)
        guard let resolved = try? rooted.resolve(rel, followLast: true) else { return true }
        return isProtected(resolved, git: git)
    }

    /// Atomarno zapiše datoteko (ustvari mape), nastavi čas spremembe druge strani. Način obstoječe (sicer 0644) ostane,
    /// biti x pa sledijo `exec`; nil = druga stran bita x ne pozna (Windows) → ostanejo.
    public static func write(_ data: Data, to url: URL, mtime: Int64, exec: Bool?) throws {
        let fm = FileManager.default
        let old = ((try? fm.attributesOfItem(atPath: url.path))?[.posixPermissions] as? NSNumber)?.intValue ?? 0o644
        try fm.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        rmdir(url.path)  // prazna mapa na mestu datoteke (mapa → datoteka); polna ostane in pisanje ne uspe
        try data.write(to: url, options: .atomic)
        try fm.setAttributes([.modificationDate: Date(timeIntervalSince1970: Double(mtime) / 1000),
                              .posixPermissions: exec.map { withExec(old, $0) } ?? old], ofItemAtPath: url.path)
    }

    /// Kot `write(_:to:)` prek odprtega korena: mape in datoteka le prek pripetih nadrejenih map, zaščitene poti nikoli (#107).
    static func write(_ data: Data, _ rel: String, in rt: ShareRoot, mtime: Int64, exec: Bool?) -> String? {
        var old = 0o644
        if let st = rt.lstat(rel), st.st_mode & S_IFMT == S_IFREG { old = Int(st.st_mode & 0o777) }
        guard rt.mkdirAll(ShareRoot.join(Array(ShareRoot.comps(rel).dropLast()))) else { return "cannot create the folder" }
        let e = rt.writeAtomic(rel, data, mode: mode_t(exec.map { withExec(old, $0) } ?? old), mtime: mtime)
        return e == 0 ? nil : String(cString: strerror(e))
    }

    /// Biti x tam, kjer je bit r (0644 → 0755); brez exec vsi biti x izklopljeni.
    static func withExec(_ mode: Int, _ exec: Bool) -> Int { mode & ~0o111 | (exec ? (mode & 0o444) >> 2 : 0) }

    /// Router: katere datoteke manifesta odjemalca potrebuje in katere je odjemalec izbrisal; `keep` ostane nedotaknjen.
    public static func plan(client: [Entry], copy: [String: Entry], keep: Set<String> = []) -> (need: [String], gone: [String]) {
        let paths = Set(client.map(\.path))
        return (client.filter { copy[$0.path]?.sha256 != $0.sha256 && !keep.contains($0.path) }.map(\.path).sorted(),
                copy.keys.filter { !paths.contains($0) && !keep.contains($0) }.sorted())
    }

    /// Router: kaj je agent spremenil v kopiji (`new`, pod `root`) glede na stanje odjemalca (`old`).
    /// Izbris le, če na poti ni datoteke ali povezave: na novo prezrta ali prevelika datoteka ni izbrisana; mapa na njenem
    /// mestu (datoteka »a« → »a/b«) pa je izbris.
    public static func diff(old: [String: Entry], new: [String: Entry], root: URL) -> Changes {
        Changes(changed: new.values.filter { old[$0.path]?.sha256 != $0.sha256 || old[$0.path]?.exec != $0.exec }
                    .sorted { $0.path < $1.path },
                deleted: old.keys.filter { p in
                    let t = (try? FileManager.default.attributesOfItem(atPath: root.appendingPathComponent(p).path))?[.type] as? FileAttributeType
                    return new[p] == nil && (t == nil || t == .typeDirectory)
                }.sorted())
    }

    /// Povzetek po apply brez preskočenih sprememb in neizbrisanih poti (kot odjemalec Go); nil, če ni bilo nič uveljavljeno.
    public static func summary(_ ch: Changes, notes: [String]) -> String? {
        let changed = ch.changed.count - notes.filter { $0.hasPrefix("skipped ") }.count
        let deleted = ch.deleted.count - notes.filter { $0.hasPrefix("not deleted ") }.count
        return changed + deleted > 0 ? "synced back from the gateway: \(changed) changed, \(deleted) deleted" : nil
    }

    /// Odjemalec po agentu: zapiše in izbriše, kar je agent spremenil. Datoteke, ki ni več različica, iz katere je agent
    /// začel (`ch.base`; spremenil jo je uporabnik ali drug agent), ne prepiše: različico routerja zapiše kot
    /// `<ime>.minigw-conflict`. Poti, prezrte pri odjemalcu, preskoči.
    /// `state` = manifest ob prenosu. Vrne sporočila za stderr in obdelane poti (potrditev routerju).
    public static func apply(_ ch: Changes, root: URL, state: inout [String: Entry], known: ((String, String) -> Bool)? = nil,
                             fetch: (String) -> Data?) -> (notes: [String], done: [String]) {
        // #107: vse prek odprtega korena (kot Go os.Root); povezave v mapi razreši `resolve`, tiste, ki mapo zapustijo, ne.
        guard let rt = ShareRoot(root) else { return (["cannot open shared folder"], []) }
        let ignore = Ignore(root: root, follow: true)  // odjemalec: mapa uporabnika
        var notes: [String] = [], done: [String] = []
        let before = state
        // #20: osnovo pošlje router; velja le različica, ki jo je ta odjemalec poslal. Sicer osnova, ki je nobena datoteka
        // nima: uporabnikova sprememba med izvajanjem ostane, agentova gre v .minigw-conflict.
        let base = { (p: String) -> String? in
            guard let b = ch.base else { return before[p]?.sha256 }
            if let v = b[p], v != before[p]?.sha256, let known, !known(p, v) { return "\u{0}unknown base" }
            return b[p]
        }
        /// Pot brez povezav za zapis ali izbris (zadnja komponenta ostane); nil = zavrnjena ali zaščitena.
        func target(_ p: String) -> String? {
            guard let full = try? rt.resolve(p, followLast: false), !isProtected(full) else { return nil }
            return full
        }
        for p in ch.deleted {  // pred spremembami: datoteka »a« → mapa »a/…«
            if isProtected(p) { notes.append("not deleted \(p): protected path"); done.append(p); continue }
            if ignore.covers(p) { done.append(p); continue }
            done.append(p)
            guard let url = resolve(p, root: root) else { continue }
            if protectedCanonical(url, root: root) { notes.append("not deleted \(p): protected path (through a link)"); continue }
            guard let full = target(p) else { notes.append("not deleted \(p): protected path (through a link)"); continue }
            guard let local = entry(rt, full, path: p, previous: state[p]) else { state[p] = nil; continue }
            if local.sha256 != base(p) { notes.append("conflict: \(p) was deleted on the gateway but changed here; kept"); continue }
            rt.remove(full)
            state[p] = nil
        }
        for e in ch.changed {
            if isProtected(e.path) { notes.append("skipped \(e.path): protected path"); done.append(e.path); continue }
            if ignore.covers(e.path) { notes.append("skipped \(e.path): ignored here"); done.append(e.path); continue }
            guard let url = resolve(e.path, root: root) else {  // potrjena, sicer bi jo router pošiljal v nedogled
                notes.append("skipped \(e.path): invalid path here"); done.append(e.path); continue
            }
            if protectedCanonical(url, root: root) { notes.append("skipped \(e.path): protected path (through a link)"); done.append(e.path); continue }
            guard let full = target(e.path) else { notes.append("skipped \(e.path): protected path (through a link)"); done.append(e.path); continue }
            if let local = entry(rt, full, path: e.path, previous: state[e.path]), local.sha256 == e.sha256 {
                // Le bit x, in le če ga uporabnik od prenosa ni spremenil sam.
                if local.exec != e.exec, local.exec != state[e.path]?.exec {  // stanje ostane: bit ostane uporabnikov
                    notes.append("kept your file mode of \(e.path) (the agent changed it too)")
                    done.append(e.path); continue
                } else if local.exec != e.exec, let m = rt.lstat(full) {
                    rt.chmod(full, mode_t(withExec(Int(m.st_mode & 0o777), e.exec)))
                }
                state[e.path] = local; done.append(e.path); continue
            }
            guard let data = fetch(e.path), sha256(data) == e.sha256 else { notes.append("skipped \(e.path): download failed"); continue }
            let local = entry(rt, full, path: e.path, previous: state[e.path])  // znova tik pred pisanjem
            if local?.sha256 != base(e.path) {  // spremenjena (ali izbrisana) tudi tukaj
                // L5: a conflict copy that is already there is never overwritten: <name>.minigw-conflict, then -2, -3 … up to 99.
                var saved: String?, tooMany = true
                for n in 1...Self.maxConflictCopies {
                    let name = Self.conflictName(e.path, n)
                    guard resolve(name, root: root) != nil, let c = target(name) else { tooMany = false; break }
                    if rt.lstat(c) != nil { continue }
                    tooMany = false
                    if write(data, c, in: rt, mtime: e.mtime, exec: e.exec) == nil { saved = name }
                    break
                }
                guard let saved else {
                    notes.append(tooMany
                        ? "conflict: \(e.path) changed here and on the gateway; \(Self.maxConflictCopies) saved copies already exist, remove some \(e.path).minigw-conflict* files; not synced"
                        : "conflict: \(e.path) changed here and on the gateway; the gateway's version could not be saved")
                    continue
                }
                notes.append("conflict: \(e.path) changed here and on the gateway; kept yours, the gateway's version is in \(saved)")
                done.append(e.path)
                continue
            }
            // Bit x agenta, razen če ga je uporabnik od prenosa spremenil sam.
            if let err = write(data, full, in: rt, mtime: e.mtime, exec: local != nil && local?.exec != state[e.path]?.exec ? nil : e.exec) {
                notes.append("cannot write \(e.path): \(err)")
                continue
            }
            state[e.path] = e
            done.append(e.path)
        }
        notes += ch.skipped.map { "not copied back (larger than 64 MB): \($0)" }
        return (notes, done)
    }
}
