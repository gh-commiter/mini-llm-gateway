import CryptoKit
import Foundation
import Synchronization

/// Tekoči procesi agentov (claude, codex, grok): `status.agents` (posodobitev jih ne prekine brez opozorila).
public enum AgentCount { public static let running = Atomic<Int>(0) }

/// Ponudnik `claude -p`: vgrajeni modeli Claude Code (opus/sonnet/haiku/fable), `claude-cli-<m>` (agent) in `claude-chat-<m>` (brez orodij).
public struct ClaudeCLIConfig: Codable, Sendable, Equatable {
    public var enabled = false
    public var executable = ""                       // prazno = samodejno iskanje
    public var allowedRoots = "~/Development"        // ločeno z vejico
    public var allowedRecords: [String: FolderRecord] = [:]  // M2: prava pot in istovetnost vsake dovoljene mape ob dodajanju (ključ: AllowedFolders.paths)
    public var tools = "Read,Grep,Glob"              // na voljo in samodejno dovoljena; prazno = brez orodij
    public var permissionMode = "dontAsk"            // brez vprašanj: kar ni dovoljeno, je zavrnjeno
    public var allowLocalTools = false               // vsa orodja Claude Code na tem Macu brez vprašanj; preglasi tools/permissionMode
    public var disabledTools: [String] = []          // izjeme pri allowLocalTools (tabela v nastavitvah)
    public var settingSources = ""                   // M2: brez nastavitev map (hooki iz dovoljene mape bi tekli zunaj sandboxa), kot Go
    public var askOthers = false          // »May ask other models«: agent vpraša drug model prehoda (AgentRun)
    public var work = ""                  // #45: najvišji način za pisanje (sync, worktree); "" = direct, vsi načini

    public init() {}

    /// Orodja z dostopom do datotek: dovoljena le v mapi seje in dovoljenih mapah (preverja Claude Code oz. sandbox).
    static let pathTools: Set<String> = ["Read", "Edit", "Write", "MultiEdit", "NotebookEdit", "Glob", "Grep", "LS", "Bash"]

    /// --minigw-ro: le ta orodja (seznam dovoljenih, da so nova orodja, ki pišejo, izključena); Bash le v sandboxu brez pisanja.
    static let readOnlyAllowed = ["Read", "Grep", "Glob", "LS", "WebSearch", "WebFetch"]
    /// Orodja, ki pišejo ali poganjajo ukaze mimo sandboxa Bash (EnterWorktree: git worktree add s hooki): pri --minigw-ro še izrecno prepovedana.
    static let writeTools = ["Edit", "Write", "MultiEdit", "NotebookEdit", "EnterWorktree", "ExitWorktree", "Monitor"]

    /// Seznam orodij le iz readOnlyAllowed (brez »Allow local tools« ni sandboxa, zato brez Bash); tudi oblike »WebFetch(domain:…)«.
    static func readOnlyTools(_ tools: String) -> String {
        tools.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { t in readOnlyAllowed.contains(String(t.prefix { $0 != "(" })) }
            .joined(separator: ",")
    }

    /// Orodja in dovoljenja agenta (claude -p ne more vprašati: kar ni dovoljeno, je zavrnjeno).
    /// Z »Allow local tools« ima agent vsa orodja, a datoteke le v `cwd` in dovoljenih mapah:
    /// Read/Edit/Write zunaj teh map niso dovoljeni, Bash teče v sandboxu Claude Code (brez branja domače mape,
    /// pisanje le v teh mapah, omrežje dovoljeno), izhoda iz sandboxa ni.
    /// `readOnly` (--minigw-ro): brez orodij za pisanje; Bash le v sandboxu brez pisanja v te mape (brez sandboxa ga ni).
    /// 0.6.0 (#106, S3): permission rules of the tools Read/Grep/Glob/Edit/Write (Read covers Grep and Glob, Edit covers
    /// Write; verified with a real `claude -p`) for the core folder and the other providers' credential homes, in
    /// every mode, also without "Allow local tools" (the tools then have no sandbox).
    /// #114: the deny rules of the gateway's own folders (core, credential homes, …) for the folders the run may use (`scopes`): not where a scope folder lives
    /// inside one of them (a remote client's mount or sync copy), see `scopedDenies`; `dropped` are allowed folders that could not be fenced off.
    static func toolDenySettings(scratch: URL?, scopes: [String]) -> (settings: [String: Any], dropped: [String]) {
        let r = scopedDenies(hidden: RouterConfig.agentDenied(kind: "claude", scratch: scratch).filter { ruleSafe($0) }, scopes: scopes.filter { ruleSafe($0) })
        return (["deny": denyRules(r.paths, tools: ["Read", "Edit"])], r.dropped)
    }

    // MARK: restricted mode ("Allow local tools" off): no sandbox, so the tool rules are the only fence (#111, 0.5.28)

    /// Without "Allow local tools" only tools whose file access the path rules cover may run: Read (also Grep, Glob, LS), Edit (also Write, MultiEdit,
    /// NotebookEdit) and the web tools. Bash, Task, MCP tools and the like run outside every rule (a real run: `python3 -c "print(open(...))"` read a denied file).
    static let restrictedAllowed = readOnlyAllowed + ["Edit", "Write", "MultiEdit", "NotebookEdit"]
    /// The tools that edit files (the Edit path rules cover them).
    static let editClass: Set<String> = ["Edit", "Write", "MultiEdit", "NotebookEdit"]
    /// Permission modes that enforce the rules (real runs: `auto` let Read, Grep and Write outside the rules through, `plan` let Read and Grep through).
    public static let restrictedModes = ["dontAsk", "acceptEdits"]

    static func toolName(_ t: String) -> String { String(t.trimmingCharacters(in: .whitespacesAndNewlines).prefix { $0 != "(" }) }

    /// The names of a tools list: split on commas, each trimmed, empty ones dropped (`Read, Grep` is two names; a name with a space went in bare before).
    static func toolNames(_ raw: String) -> [String] {
        raw.split(separator: ",").map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }.filter { !$0.isEmpty }
    }

    /// The one rule for a tools text (Settings and the admin API): names of letters, digits and underscore. nil = fine.
    static func toolsTextProblem(_ raw: String) -> String? {
        guard let bad = toolNames(raw).first(where: { $0.range(of: "^[A-Za-z0-9_]+$", options: .regularExpression) == nil }) else { return nil }
        return "tools: \"\(bad)\" is not a tool name (comma-separated names of letters, digits and _, e.g. Read,Grep,Glob)"
    }

    /// Entries of a `tools` list that a restricted run must not get.
    static func unsafeRestricted(_ tools: String) -> [String] { toolNames(tools).filter { !restrictedAllowed.contains(toolName($0)) } }

    /// A folder path that can go into a permission rule as it is: no parentheses, glob characters, comma, backslash, `!`, control
    /// characters, no leading or trailing space in the path or in one of its components (they could split or widen a rule).
    static func ruleSafe(_ path: String) -> Bool {
        !path.isEmpty && path.split(separator: "/", omittingEmptySubsequences: false).allSatisfy({ $0 == $0.trimmingCharacters(in: .whitespacesAndNewlines) }) && !path.contains { "()*?[]{},\\!".contains($0) || $0.isNewline || $0.asciiValue.map { $0 < 32 } == true }
    }

    /// What is wrong with this configuration without "Allow local tools" (nil = fine); the flags limit the check to what a request changed.
    public enum RestrictedIssue: Equatable {
        case toolName(String), tool(String), mode(String), folder(String)
    }

    public func restrictedIssue(tools checkTools: Bool = true, mode checkMode: Bool = true, folders checkFolders: Bool = true) -> RestrictedIssue? {
        guard !allowLocalTools else { return nil }
        if checkTools {
            if let bad = Self.toolNames(tools).first(where: { $0.range(of: "^[A-Za-z0-9_]+$", options: .regularExpression) == nil }) { return .toolName(bad) }
            if let bad = Self.unsafeRestricted(tools).first { return .tool(bad) }
        }
        if checkMode, !Self.restrictedModes.contains(permissionMode) { return .mode(permissionMode) }
        if checkFolders, let bad = allowedRoots.split(separator: ",").map({ $0.trimmingCharacters(in: .whitespaces) }).first(where: { !$0.isEmpty && !Self.ruleSafe($0) }) { return .folder(bad) }
        return nil
    }

    /// The English text of the issue (admin API, logs); the Settings pane has its own localised texts.
    public func restrictedProblem(tools checkTools: Bool = true, mode checkMode: Bool = true, folders checkFolders: Bool = true) -> String? {
        switch restrictedIssue(tools: checkTools, mode: checkMode, folders: checkFolders) {
        case nil: return nil
        case .toolName(let n)?: return "tools: \"\(n)\" is not a tool name (comma-separated names of letters, digits and _, e.g. Read,Grep,Glob)"
        case .tool(let n)?:
            return "tools: \(n) needs \"Allow local tools\" (without it the tool runs without a sandbox, outside the path rules); allowed here: \(Self.restrictedAllowed.joined(separator: ", ")). Turn on \"Allow local tools\" (commands then run in a sandbox) or remove it."
        case .mode(let m)?: return "permission mode \(m) does not enforce the path rules; use \(Self.restrictedModes.joined(separator: " or ")) (or turn on \"Allow local tools\")"
        case .folder(let f)?:
            return "allowed folder \(f) has a character that cannot be used in a permission rule (parentheses, * ? [ ] { }, backslash, !, a control character): choose another folder or turn on \"Allow local tools\""
        }
    }

    /// The mode a restricted run uses: one that enforces the rules (a stored `auto` or `plan` becomes dontAsk, logged once).
    var enforcedMode: String {
        if Self.restrictedModes.contains(permissionMode) { return permissionMode }
        Self.logOnce("claude permission mode \(permissionMode) does not enforce the path rules of a restricted run: using dontAsk")
        return "dontAsk"
    }

    /// T5: the sentence the agent gets (and tells the user) when the session folder's path has a character that cannot go into a permission rule, so its edit tools are off.
    func editToolsOffNote(cwd: String) -> String? {
        guard !allowLocalTools, !Self.ruleSafe(cwd), Self.toolNames(tools).contains(where: { Self.editClass.contains(Self.toolName($0)) }) else { return nil }
        // the path is client-chosen: quoted as a JSON string (newlines and instruction-like text stay data)
        let quoted = (try? JSONSerialization.data(withJSONObject: cwd, options: [.fragmentsAllowed, .withoutEscapingSlashes])).map { String(decoding: $0, as: UTF8.self) } ?? "\"\""
        return "Edit tools are off for this folder: its path (a JSON string: \(quoted)) contains a character that cannot go into a permission rule (parentheses, * ? [ ] { }, comma, backslash, !, or a space at an end of a name). Tell the user: rename the folder or turn on \"Allow local tools\"."
    }

    nonisolated(unsafe) private static var logged = Set<String>()
    private static let logLock = NSLock()
    static func logOnce(_ line: String) {
        logLock.lock(); defer { logLock.unlock() }
        if logged.insert(line).inserted { FileHandle.standardError.write(Data("minigw: \(line)\n".utf8)) }
    }

    /// T3: with setting sources `project` or `local` Claude Code reads `.claude/settings*.json` of the folder (hooks run unsandboxed on the next run; `allow` and
    /// `additionalDirectories` widen the rules): the edit tools may not write `.claude` in the session folder or an allowed folder, nested too (real run: stops Write).
    /// Claude Code reads `.claude/settings*.json` of the folder with the setting sources `project` or `local` (`user` is the owner's home): denied unless the sources are empty or only `user`.
    var readsFolderSettings: Bool { Self.readsFolderSettings(settingSources) }
    static func sourceEntries(_ sources: String) -> [String] { sources.split(separator: ",").map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }.filter { !$0.isEmpty } }
    static func readsFolderSettings(_ sources: String) -> Bool {  // V8: unless every source is exactly `user` (or there are none): Claude Code trims like JS, so no guessing about `project\n`
        let entries = sourceEntries(sources)
        return !entries.isEmpty && !entries.allSatisfy { $0 == "user" }
    }

    func claudeSettingsEditDenies(dirs: [String]) -> [String] {
        !readsFolderSettings ? [] : dirs.flatMap { ["Edit(/\($0)/.claude/**)", "Edit(/\($0)/**/.claude/**)"] }
    }

    /// Edit rules that keep the agent from planting what git of the owner runs: `.git` config, hooks, info and the redirects, in the folder
    /// and nested (the same as the sandbox branch's N3 rules; only Edit(...) rules are matched, and they stop Write too: real run).
    static func gitEditDenies(dirs: [String]) -> [String] {
        dirs.flatMap { d in gitDenies.flatMap { g in ["/\(d)/.git/\(g)", "/\(d)/.git/\(g)/**", "/\(d)/**/.git/\(g)", "/\(d)/**/.git/\(g)/**"].map { "Edit(\($0))" } }
            + ["Edit(/\(d)/.git)", "Edit(/\(d)/**/.git)"] } + submoduleEditDenies(dirs: dirs).map { "Edit(\($0))" } + gitDataEditDenies(dirs: dirs)
    }

    /// 0.6.0 (#112): the client's guard lets a direct-mode agent write git's own data so that Bash (sandboxed mode only) can commit; the file tools
    /// (Edit, Write, MultiEdit) never touch `.git` (a hand-written ref or index is not a commit; checked with a real `claude -p`: this rule does not
    /// stop the sandbox's Bash from committing). Both branches, so the restricted mode (no Bash) stays as closed as it was.
    static func gitDataEditDenies(dirs: [String]) -> [String] {
        dirs.flatMap { d in ["Edit(/\(d)/.git/**)", "Edit(/\(d)/**/.git/**)"] }
    }

    /// The tools that read or write files: allowed only with a path rule (`T(./**)` and `T(//folder/**)`, the double slash is an absolute path).
    static let pathToolSet: Set<String> = ["Read", "Edit", "Write", "MultiEdit", "NotebookEdit", "Glob", "Grep", "LS"]
    /// Claude Code matches path rules only for Read and Edit ("Write(...) rules are not matched, Edit covers all file-editing tools"): Write, MultiEdit and NotebookEdit get the Edit rule.
    static func scoped(_ t: String, dirs: [String]) -> [String] {
        let r = ["Write", "MultiEdit", "NotebookEdit"].contains(t) ? "Edit" : t
        return ["\(r)(./**)"] + dirs.dropFirst().map { "\(r)(/\($0)/**)" }
    }

    /// The roots the restricted mode denies to the file tools: what the other agents' homes, the core and the state need (`agentDenied`) and everything the sandboxes hide
    /// (Scratch, its `.old-*` siblings, the app folder: `hiddenScratch`); main denied the second set, the 0.6.0 merge had lost it (#116 A1).
    static func hiddenRoots(scratch: URL?) -> [String] {
        var seen = Set<String>()
        return (RouterConfig.agentDenied(kind: "claude", scratch: scratch) + (scratch.map(RouterConfig.hiddenScratch) ?? [])).filter { seen.insert($0).inserted }
    }

    /// #114: which of the hidden folders (the gateway's app folder, Scratch, the Copilot cache, the core …) may be denied to the tools without denying the run's own files.
    /// A deny beats an allow, and a remote client's folder lives INSIDE hidden roots (`…/Mini Gateway/mounts/<dir>`, `Scratch/sync/<…>`): denying the root would deny
    /// the session. So, per hidden root H and the scope folders (the session folder and the checked allowed folders):
    ///  - no scope folder inside H: H is denied;
    ///  - a scope folder inside H: H is NOT denied: the allow side is only the scope folders, so everything else in H (other clients' mounts and copies, the app's own
    ///    files) is refused by default. This is only safe while no allowed folder contains H: `AllowedFolders.checked` and the save-time checks refuse allowed folders
    ///    that contain, equal or lie inside the app folder, Scratch or the Copilot cache; if one gets here anyway it is `dropped` (not used for the run).
    static func scopedDenies(hidden: [String], scopes: [String]) -> (paths: [String], dropped: [String]) {
        func variants(_ p: String) -> [String] {
            var v = [p]
            if let r = Sync.realResolving(URL(fileURLWithPath: p))?.path, r != p { v.append(r) }
            return v
        }
        func under(_ a: String, _ b: String) -> Bool { a == b || a.hasPrefix(b + "/") }
        func underAny(_ a: [String], _ b: [String]) -> Bool { a.contains { x in b.contains { under(x, $0) } } }
        var out: [String] = [], dropped = Set<String>(), seen = Set<String>()
        for h in hidden where seen.insert(h).inserted {
            let hv = variants(h)
            let inner = scopes.filter { underAny(variants($0), hv) }
            if inner.isEmpty { out.append(h); continue }
            for o in scopes where !inner.contains(o) && underAny(hv, variants(o)) { dropped.insert(o) }
        }
        if !dropped.isEmpty { logOnce("claude: the allowed folder(s) \(dropped.sorted().joined(separator: ", ")) contain a gateway folder that a session folder lives in and are not used for this run") }
        return (out, dropped.sorted())
    }

    /// The rules for denied paths: the folder's contents and the entry itself (a file).
    static func denyRules(_ paths: [String], tools: [String]) -> [String] { paths.flatMap { p in tools.flatMap { ["\($0)(/\(p)/**)", "\($0)(/\(p))"] } } }

    /// `directGit` (0.7.0): the session folder is the mount of a remote client in direct mode (the client's guard and git watch apply); only then, and only when its `.git` is a
    /// real directory, may the shell write git's own data there (sandboxDenyWrite). Every other folder keeps its whole `.git` entry closed.
    func agentArgs(cwd: URL, allTools: [String], scratch: URL? = nil, readOnly: Bool = false, folders: AllowedFolders, checkedPaths: [String]? = nil, directGit: Bool = false) -> [String] {
        // #111: without "Allow local tools" the tools have no sandbox, and a bare `--allowedTools Read` means any path (verified with a real
        // `claude -p`: ~/.ssh, a sibling folder, `../`, and Write outside the folder all worked). Every path tool is scoped as in Go (serve_cli.go
        // agentArgs): the session's folder and one rule per checked allowed folder (+ --add-dir); the deny rules below stay.
        var dirs = [cwd.path] + (checkedPaths ?? folders.folders(allowedRoots, excluding: cwd.path, scratch: scratch))
        guard allowLocalTools else {
            // #111: a bare `--allowedTools Read` means any path (real `claude -p`: ~/.ssh, a sibling folder, `../`, Write outside the folder all worked), so every
            // path tool is scoped as in Go (serve_cli.go agentArgs): the session's folder and one rule per checked allowed folder (+ --add-dir). A folder whose path
            // cannot go into a rule as it is (S5) is skipped (the session's own folder then gets no edit tools); the names are trimmed (S1: ` Grep` went in bare).
            // never more than the path rules cover; U1: a path tool is reduced to its bare NAME (a stored `Read(/etc/**)` would be the owner's rule without the folder scope), web tools keep their `(domain:…)`
            let allowedNames = readOnly ? Self.readOnlyAllowed : Self.restrictedAllowed
            var names: [String] = []
            for t in Self.toolNames(tools) where allowedNames.contains(Self.toolName(t)) {
                // V6: only a plain WebFetch/WebSearch entry (optionally with domain:…) is kept as written; anything else (a space could make Claude Code read a second entry) is the bare name
                let n = t.range(of: #"^(WebFetch|WebSearch)(\(domain:[A-Za-z0-9.*-]+\))?$"#, options: .regularExpression) != nil ? t : Self.toolName(t)
                if !names.contains(n) { names.append(n) }
            }
            var extra = dirs.dropFirst().filter { Self.ruleSafe($0) }
            if extra.count != dirs.count - 1 { Self.logOnce("claude: allowed folders with a character that cannot go into a permission rule are skipped: \(dirs.dropFirst().filter { !Self.ruleSafe($0) }.joined(separator: ", "))") }
            let scopeDirs0 = [cwd.path] + extra
            let hiddenDenied = Self.scopedDenies(hidden: Self.hiddenRoots(scratch: scratch).filter { Self.ruleSafe($0) }, scopes: scopeDirs0)
            let copilotDenied = Self.scopedDenies(hidden: Self.scratchPaths(RouterConfig.copilotCache).filter { Self.ruleSafe($0) }, scopes: scopeDirs0)
            extra = extra.filter { !hiddenDenied.dropped.contains($0) && !copilotDenied.dropped.contains($0) }  // #114: an allowed folder around a hidden root that cannot be fenced off
            let scopeDirs = [cwd.path] + extra
            if !Self.ruleSafe(cwd.path) {
                Self.logOnce("claude: the session folder \(cwd.path) has a character that cannot go into a permission rule: no edit tools")
                names = names.filter { !Self.editClass.contains(Self.toolName($0)) }
            }
            var allowed: [String] = []
            for x in names.flatMap({ Self.pathToolSet.contains($0) ? Self.scoped($0, dirs: scopeDirs) : [$0] }) where !allowed.contains(x) { allowed.append(x) }
            // S3: what the sandbox branch denies for git (config, hooks, info, redirects) as Edit rules, and the gateway's own folders
            var deny: [String] = []
            if names.contains(where: { Self.editClass.contains(Self.toolName($0)) }) { deny += Self.gitEditDenies(dirs: scopeDirs) + claudeSettingsEditDenies(dirs: scopeDirs) }
            // the gateway's own folders (app support, Scratch) and the Copilot package cache: never read or edited by these tools, except where a scope folder lives inside them (#114)
            deny += Self.denyRules(hiddenDenied.paths, tools: ["Read", "Edit"]) + Self.denyRules(copilotDenied.paths, tools: ["Edit"])
            return ["--tools", names.joined(separator: ","), "--allowedTools", allowed.joined(separator: ","), "--permission-mode", enforcedMode]
                + (deny.isEmpty ? [] : ["--disallowedTools", deny.joined(separator: ",")])
                + extra.flatMap { ["--add-dir", $0] }
        }

        // #116 B4: a folder whose path cannot go into a rule keeps no `.git` Edit/Write denies, so it is not used (an allowed folder is skipped, as in the restricted
        // branch); for the session's own folder the file tools are switched off instead (Bash stays, in its sandbox with the denyWrite paths, which are not rules)
        let skipped = dirs.dropFirst().filter { !Self.ruleSafe($0) }
        if !skipped.isEmpty { Self.logOnce("claude: allowed folders with a character that cannot go into a permission rule are skipped: \(skipped.joined(separator: ", "))"); dirs = [dirs[0]] + dirs.dropFirst().filter { Self.ruleSafe($0) } }
        let editToolsOff = !Self.ruleSafe(cwd.path)
        if editToolsOff { Self.logOnce("claude: the session folder \(cwd.path) has a character that cannot go into a permission rule: no edit tools") }
        var denySettings = Self.toolDenySettings(scratch: scratch, scopes: dirs)
        if !denySettings.dropped.isEmpty {  // #114: an allowed folder around a gateway folder that cannot be fenced off is not used
            dirs = dirs.filter { !denySettings.dropped.contains($0) }
            denySettings = Self.toolDenySettings(scratch: scratch, scopes: dirs)
        }
        let sandbox: [String: Any] = ["sandbox": [
            "enabled": true, "failIfUnavailable": true, "autoAllowBashIfSandboxed": true, "allowUnsandboxedCommands": false,
            "network": ["allowedDomains": ["*"]],
            // #26 (N2): paket Copilot nikoli za pisanje (naloži ga priprava paketa), tudi če je v dovoljeni mapi.
            // --minigw-ro: pisanje v te mape prepovedano (denyWrite velja tudi za delovno mapo, ki jo Claude Code dovoli sam).
            "filesystem": ["denyRead": ["~"] + (scratch.map(RouterConfig.hiddenScratch) ?? []), "allowRead": dirs, "allowWrite": readOnly ? [] : dirs,
                           "denyWrite": sandboxDenyWrite(dirs: dirs, readOnly: readOnly, directGit: directGit ? cwd.path : nil)],  // native v mapi sami (H1); N3: tudi ugnezdeni (macOS glob)
        ], "permissions": denySettings.settings]
        let settings = String(decoding: try! JSONSerialization.data(withJSONObject: sandbox, options: [.sortedKeys]), as: UTF8.self)
        // --minigw-ro: --tools le iz seznama dovoljenih (in Bash v sandboxu brez pisanja), drugih orodij agent nima.
        let roTools = (Self.readOnlyAllowed + ["Bash"]).filter { !disabledTools.contains($0) }
        let others = allTools.filter { !Self.pathTools.contains($0) && !disabledTools.contains($0) && (!readOnly || roTools.contains($0)) }
        // N3: nastavitve, hooki in preusmeritve ugnezdenih .git tudi ne z orodji Edit/Write (kot regex v Native.sandboxProfile)
        let nestedGit: [String] = readOnly ? [] : Self.nestedGitEditWriteDenies(dirs: dirs)  // tudi datoteka gitdir: (podmodul) ali .git sam
        let denied = disabledTools + (editToolsOff ? Array(Self.editClass.sorted()) : []) + (readOnly ? Self.writeTools.filter { !disabledTools.contains($0) } : []) + nestedGit + (readOnly ? [] : claudeSettingsEditDenies(dirs: dirs) + Self.gitDataEditDenies(dirs: dirs))
        return ["--tools", readOnly ? roTools.joined(separator: ",") : "default", "--permission-mode", "acceptEdits", "--settings", settings]
            + dirs.dropFirst().flatMap { ["--add-dir", $0] }
            + (others.isEmpty ? [] : ["--allowedTools", others.joined(separator: ",")])
            + (denied.isEmpty ? [] : ["--disallowedTools", denied.joined(separator: ",")])
    }

    /// Environment of a sandboxed run's git (direct mode too): the sandbox hides the home folder, and git treats an unreadable `~/.gitconfig` as fatal, so the run
    /// gets no user and system configuration (the owner's hooksPath, excludes, attributes and fsmonitor cannot act with the agent's hands either); `.git/config` of the
    /// folder (identity, remotes) stays. The same as the worktree's, minus its clone-only pairs.
    /// `mount` (the direct-mode mount of a remote client): the mount shows every file as -rwx------, so git ignores the executable bit there (core.fileMode false): a new file is
    /// recorded as 100644 and an existing file keeps the mode it has in the repository. A local folder has its real modes.
    static func sandboxGitEnv(mount: Bool) -> [String: String] {
        var env = ["GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0", "GIT_CONFIG_COUNT": mount ? "5" : "4",
                   "GIT_CONFIG_KEY_0": "core.hooksPath", "GIT_CONFIG_VALUE_0": "/dev/null", "GIT_CONFIG_KEY_1": "core.excludesFile", "GIT_CONFIG_VALUE_1": "/dev/null",
                   "GIT_CONFIG_KEY_2": "core.attributesFile", "GIT_CONFIG_VALUE_2": "/dev/null", "GIT_CONFIG_KEY_3": "core.fsmonitor", "GIT_CONFIG_VALUE_3": "false"]
        if mount { env["GIT_CONFIG_KEY_4"] = "core.fileMode"; env["GIT_CONFIG_VALUE_4"] = "false" }
        return env
    }

    /// #187: the git environment of the Claude CLI harness in direct and sync mode with local tools. The harness is not under a sandbox there and runs git itself
    /// (`git status` at start) in the client's folder, whose `.git/config` and attributes the client writes (filter.*.clean, diff.external, textconv, gpg.program …):
    /// the harness has NO repository (GIT_DIR=/dev/null, no search above the folder), as Copilot's. Its Bash gets the repository back through `envFile`
    /// (CLAUDE_ENV_FILE: Claude Code reads it and runs it ahead of every Bash command, never for its own git), so the agent's git works as before, under the sandbox.
    static func harnessGitEnv(mount: Bool, cwd: URL, envFile: String) -> [String: String] {
        sandboxGitEnv(mount: mount).merging(["GIT_DIR": "/dev/null", "GIT_CEILING_DIRECTORIES": cwd.deletingLastPathComponent().path, "CLAUDE_ENV_FILE": envFile]) { $1 }
    }
    /// #187 (M1: local tools off too, where the Seatbelt self-check may have failed): the environment of every direct or sync agent run's harness. `envFile` nil: local
    /// tools off, no Bash, so no file and no CLAUDE_ENV_FILE.
    static func harnessEnv(_ env: [String: String], mount: Bool, cwd: URL, envFile: String?) -> [String: String] {
        var git = harnessGitEnv(mount: mount, cwd: cwd, envFile: envFile ?? "")
        if envFile == nil { git["CLAUDE_ENV_FILE"] = nil }
        return env.filter { !$0.key.hasPrefix("GIT_") }.merging(git) { $1 }
    }
    /// What `envFile` holds: the Bash commands find the folder's repository as before #187.
    static let bashGitEnvScript = "unset GIT_DIR GIT_CEILING_DIRECTORIES\n"

    /// M4: .git, ki ga bere git lastnika: nastavitve, hooki, atributi in preusmeritve na drug gitdir (commondir,
    /// povezani worktree-ji z gitdir, commondir in config.worktree).
    static let gitDenies = ["config", "config.worktree", "hooks", "info", "commondir", "worktrees"]
    /// V1, V5: a submodule's git directory (`.git/modules/<sub>/`) is read by the owner's git like the top-level one: config, hooks, info, and `commondir` or
    /// `worktrees`, which redirect git to another directory's config and hooks. The same list, so that they cannot drift; objects, index, HEAD and refs stay writable
    /// (a commit inside a submodule). At 0.5.27 nothing under `.git/modules` was denied except through the sandbox's whole-`.git` entry (still there).
    static let submoduleDenies = gitDenies

    /// 0.6.0 (#112) direct mode: the agent commits in the client's repository, so git's own data under `.git` is writable (index, objects, refs, HEAD,
    /// logs, packed-refs) and only what the owner's git runs or follows is denied: config, hooks, info (attributes), the redirects (commondir, shallow,
    /// grafts, objects/info/alternates), linked worktrees (`git worktree add` by the agent does not work), the state a rebase or cherry-pick sequence
    /// leaves (rebase-merge, rebase-apply, sequencer: an `exec` line in git-rebase-todo would run when the owner continues it) and the legacy remotes
    /// and branches. The client's guard (Sync.gitDirWritable, Go gitDirWritable) holds the same list as an allow list and is the final word; `.git` itself
    /// (replaced by a file or a link) is the guard's too, a Seatbelt path rule cannot name the entry without its contents.
    static let directGitDenies = ["config", "config.worktree", "hooks", "info", "commondir", "worktrees", "shallow", "grafts", "rebase-merge", "rebase-apply",
                                  "sequencer", "remotes", "branches", "objects/info/alternates", "objects/info/http-alternates", "refs/replace", "logs/refs/replace", "modules"]
    /// The same for the git directory of a submodule (`.git/modules/<name>/`; `info` covers objects/info there).
    static let directModuleDenies = ["config", "config.worktree", "hooks", "info", "commondir", "worktrees", "shallow", "grafts", "rebase-merge", "rebase-apply", "sequencer"]

    /// V7: the existing git directories of the submodules under a `.git` folder (a directory with a HEAD file; nested submodules too), for profiles that take literal paths.
    static func submoduleGitDirs(_ git: String) -> [String] {
        var out: [String] = []
        func walk(_ dir: String, _ depth: Int) {
            guard depth < 8, let names = try? FileManager.default.contentsOfDirectory(atPath: dir) else { return }
            for n in names.sorted() {
                let p = dir + "/" + n
                var st = stat()
                guard lstat(p, &st) == 0, st.st_mode & S_IFMT == S_IFDIR else { continue }  // no links
                var h = stat()
                if lstat(p + "/HEAD", &h) == 0 { out.append(p); walk(p + "/modules", depth + 1) } else { walk(p, depth + 1) }
            }
        }
        walk(git + "/modules", 0)
        return out
    }

    /// The closed paths (`deny`) that exist in the submodules' git directories under a `.git` folder, literally (profiles and rules that take literal paths).
    static func submoduleGitPaths(_ git: String, deny: [String] = submoduleDenies) -> [String] {
        submoduleGitDirs(git).flatMap { m in deny.map { m + "/" + $0 }.filter { var st = stat(); return lstat($0, &st) == 0 } }
    }

    /// #113: the `.git` folders of the nested repositories under `root` (not its own `.git`), found at launch by a bounded walk (depth 4, 2000 entries, no links,
    /// not into `.git` or the usual build folders). The globs of the deny rules name entries only, so a nested repository's closed paths are listed literally.
    static func nestedGitDirs(_ root: String) -> [String] {
        var out: [String] = [], visited = 0
        let skip: Set<String> = ["node_modules", ".build", "target", "DerivedData", ".gradle", ".venv", "Pods"]
        func walk(_ dir: String, _ depth: Int) {
            guard depth < 4, let names = try? FileManager.default.contentsOfDirectory(atPath: dir) else { return }
            for n in names.sorted() {
                visited += 1
                guard visited <= 2000 else { return }
                let p = dir + "/" + n
                var st = stat()
                guard lstat(p, &st) == 0, st.st_mode & S_IFMT == S_IFDIR else { continue }  // no links
                if n == ".git" { if depth > 0 { out.append(p) } } else if !skip.contains(n) { walk(p, depth + 1) }
            }
        }
        walk(root, 0)
        return out
    }

    /// The sandbox's denyWrite: the Copilot package cache, the folders themselves with --minigw-ro, else the git paths the owner's git runs (config, hooks, info,
    /// redirects; nested; the submodules' config, hooks and info) and, with setting sources, `.claude`.
    func sandboxDenyWrite(dirs: [String], readOnly: Bool, directGit: String? = nil) -> [String] {
        var out: [String] = Self.scratchPaths(RouterConfig.copilotCache)
        if readOnly { return out + dirs }
        for d in dirs {
            for g in Self.directGitDenies { out += [d + "/.git/" + g, d + "/**/.git/" + g] }
            // The folder's own `.git` entry: closed (a `d/**/.git` glob also matches `d/.git` itself, so a `gitdir:` file cannot be rewritten and a missing one not created) except in the
            // session folder of a direct-mode mount whose `.git` is a real directory (lstat: not a link, not a file): there the client's guard and git watch apply and a commit needs index,
            // objects, refs, HEAD, logs. Inside it the literal and glob entries above stay closed for the shell: config, config.worktree, hooks, info, commondir, worktrees, shallow, grafts,
            // rebase-merge, rebase-apply, sequencer, remotes, branches, objects/info/(http-)alternates, refs/replace, logs/refs/replace, modules; a commit writes none of them.
            var st = stat()
            let ownGitOpen = d == directGit && lstat(d + "/.git", &st) == 0 && st.st_mode & S_IFMT == S_IFDIR
            out.append(ownGitOpen ? d + "/*/**/.git" : d + "/**/.git")
            for g in Self.directModuleDenies { out += [d + "/.git/modules/**/" + g, d + "/**/.git/modules/**/" + g] }
            // #113: the globs name the entries only, so `mv .git/modules m`, a write in m/sub/config and a move back got past them (a real run); a literal path also
            // makes the sandbox refuse a rename of the folders above it. The submodules' closed paths that exist now, literally.
            out += Self.submoduleGitPaths(d + "/.git", deny: Self.directModuleDenies)
            out += Self.nestedGitDirs(d)  // a nested repository's git directory is closed whole (the watch audits the share's own repository only), literally: the globs name entries only
            if !settingSources.trimmingCharacters(in: .whitespaces).isEmpty { out += [d + "/.claude", d + "/**/.claude"] }
        }
        return out
    }

    /// N3: the same git paths as Edit and Write deny rules (nested too, `.git` itself, the submodules' config, hooks and info).
    static func nestedGitEditWriteDenies(dirs: [String]) -> [String] {
        var rules: [String] = []
        let dirs = dirs.filter { ruleSafe($0) }  // #113: a folder with a character that cannot go into a rule is skipped, as in the restricted branch
        for d in dirs {
            for g in directGitDenies { rules += ["/\(d)/**/.git/\(g)", "/\(d)/**/.git/\(g)/**"] }
            rules.append("/\(d)/**/.git")
            rules += ["/\(d)/*/**/.git/**"]  // a nested repository's git directory whole (not the share's own, which `**` would also match without a folder in between)
        }
        rules += dirs.flatMap { d in directModuleDenies.flatMap { g in ["/\(d)/**/.git/modules/**/\(g)", "/\(d)/**/.git/modules/**/\(g)/**"] } }
        return rules.flatMap { r in ["Edit(\(r))", "Write(\(r))"] }
    }

    /// V1: Edit rules (and the sandbox's denyWrite globs) for the submodules' config, hooks and info, top-level and nested.
    static func submoduleEditDenies(dirs: [String]) -> [String] {
        dirs.flatMap { d in submoduleDenies.flatMap { g in ["/\(d)/.git/modules/**/\(g)", "/\(d)/.git/modules/**/\(g)/**", "/\(d)/**/.git/modules/**/\(g)", "/\(d)/**/.git/modules/**/\(g)/**"] } }
    }

    /// --minigw-work=worktree: vsa orodja (tudi Bash) vedno v peskovniku Claude Code (brez stikala za izklop):
    /// pisanje le v klon in predpomnilnike gradnje (Worktree.writable), branje domače mape le tam, omrežje po nastavitvi.
    /// denyWrite: .git klona (config, hooks, info, commondir) in nastavitve gradnje lastnika (Native.buildCacheDenies).
    /// Iz ~/.m2 le branje settings.xml in toolchains.xml (Maven); pisanje le v svoj lokalni repozitorij (MAVEN_OPTS).
    /// `read`: objekti, ki jih git v klonu bere prek alternates (zrcalo v Scratch, pri native repozitorij uporabnika).
    /// `gits`: .git vseh klonov (vrhnji in ugnezdeni); prazno = le vrhnji.
    func worktreeArgs(root: URL, maven: URL, cwd: URL, allTools: [String], network: Bool, scratch: URL? = nil, read: [URL] = [],
                      gits: [String] = []) -> [String] {
        let dirs = Worktree.writable(root: root, maven: maven)
        let denySettings = Self.toolDenySettings(scratch: scratch, scopes: dirs)  // #114: the clone lives under Scratch
        let sandbox: [String: Any] = ["sandbox": [
            "enabled": true, "failIfUnavailable": true, "autoAllowBashIfSandboxed": true, "allowUnsandboxedCommands": false,
            "network": ["allowedDomains": network ? ["*"] : []],
            // Nič iz DARWIN_USER_TEMP_DIR (peskovnik Claude Code ne zna »le znotraj mape«): swift build in xcodebuild
            // agenta lahko ne uspeta (gradnja z minigw run ali v načinu sync); Maven deluje.
            "filesystem": ["denyRead": ["~"] + (scratch.map(RouterConfig.hiddenScratch) ?? []), "allowRead": dirs + Self.mavenConfig() + read.map(\.path), "allowWrite": dirs,
                           "denyWrite": (gits.isEmpty ? [root.path + "/.git"] : gits).flatMap { g in  // #113: the one shared list (gitDenies) and the submodule git folders, as the Codex profile
                                   Self.gitDenies.map { g + "/" + $0 } + Self.submoduleGitPaths(g) + Self.submoduleDenies.map { g + "/modules/**/" + $0 } }
                               + [(Worktree.tmpLink(root) as NSString).deletingLastPathComponent]  // #67 M2: koren povezav TMPDIR
                               + Native.buildCacheDenies().paths + Self.scratchPaths(RouterConfig.copilotCache)],
        ], "permissions": denySettings.settings]
        let settings = String(decoding: try! JSONSerialization.data(withJSONObject: sandbox, options: [.sortedKeys]), as: UTF8.self)
        let others = allTools.filter { !Self.pathTools.contains($0) && !disabledTools.contains($0) }
        // Urejanje .git (tudi ugnezdenega) z orodji Edit/Write ne: nastavitve in hooke bere git, ki ga poganja sam claude.
        let gitEdits = ["/.git", "/.git/**", "/**/.git", "/**/.git/**"].map { "Edit(/" + root.path + $0 + ")" }
        return ["--tools", "default", "--permission-mode", "acceptEdits", "--settings", settings]
            + (cwd.path == root.path ? [] : ["--add-dir", root.path])
            + (others.isEmpty ? [] : ["--allowedTools", others.joined(separator: ",")])
            + ["--disallowedTools", (disabledTools + gitEdits).joined(separator: ",")]
    }

    /// M1: Scratch (kopije drugih naprav, zrcala) dobesedno in kanonično v denyRead: tudi zunaj domače mape (zunanji SSD).
    /// Mapa seje in klon v njem ostaneta berljiva (allowRead je natančnejši). denyWrite ne: zapisovati je dovoljeno le v
    /// allowWrite (mapa seje, klon, dovoljene mape), Scratch pa ne sme biti v dovoljeni mapi (scratchProblem).
    static func scratchPaths(_ scratch: URL?) -> [String] {
        guard let scratch else { return [] }
        return Array(Set([scratch.path, Sync.real(scratch)?.path].compactMap { $0 })).sorted()
    }

    /// ~/.m2/settings.xml in toolchains.xml (dobesedno in kanonično, če sta povezavi).
    static func mavenConfig(home: String = NSHomeDirectory()) -> [String] {
        ["settings.xml", "toolchains.xml"].flatMap { f -> [String] in
            let p = home + "/.m2/" + f
            return Sync.real(URL(fileURLWithPath: p)).map { $0.path == p ? [p] : [p, $0.path] } ?? [p]
        }
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        let d = ClaudeCLIConfig()
        enabled = try c.decodeIfPresent(Bool.self, forKey: .enabled) ?? d.enabled
        executable = try c.decodeIfPresent(String.self, forKey: .executable) ?? d.executable
        allowedRoots = try c.decodeIfPresent(String.self, forKey: .allowedRoots) ?? d.allowedRoots
        allowedRecords = try c.decodeIfPresent([String: FolderRecord].self, forKey: .allowedRecords) ?? d.allowedRecords
        tools = try c.decodeIfPresent(String.self, forKey: .tools) ?? d.tools
        permissionMode = try c.decodeIfPresent(String.self, forKey: .permissionMode) ?? d.permissionMode
        allowLocalTools = try c.decodeIfPresent(Bool.self, forKey: .allowLocalTools) ?? d.allowLocalTools
        disabledTools = try c.decodeIfPresent([String].self, forKey: .disabledTools) ?? d.disabledTools
        settingSources = try c.decodeIfPresent(String.self, forKey: .settingSources) ?? d.settingSources
        askOthers = try c.decodeIfPresent(Bool.self, forKey: .askOthers) ?? d.askOthers
        work = try c.decodeIfPresent(String.self, forKey: .work) ?? d.work
        if settingSources == "project,local" { settingSources = "" }  // M2: stara privzeta vrednost → nova; izrecna druga ostane
    }
}

public enum ClaudeCLI {
    static let families = ["opus", "sonnet", "haiku", "fable"]
    static let chatPrefix = "claude-chat-"  // brez orodij; ni več v seznamu, ostane zaradi shranjenih izbir
    static let agentPrefix = "claude-cli-"  // agent z orodji v mapi seje (tudi priklopljeni mapi z drugega Maca)

    /// Model za `claude --model` in ali je način vsiljeno »chat« (brez orodij).
    static func match(_ model: String) -> (cliModel: String, chatOnly: Bool)? {
        for (prefix, chat) in [(chatPrefix, true), (agentPrefix, false)] where model.hasPrefix(prefix) {
            let m = String(model.dropFirst(prefix.count))
            return families.contains(where: { m.hasPrefix($0) || m.hasPrefix("claude-\($0)") }) ? (m, chat) : nil
        }
        if families.contains(model) { return (model, false) }
        return families.contains(where: { model.hasPrefix("claude-\($0)") }) ? (model, false) : nil
    }

    struct Turn: Equatable, Sendable {
        let role: String
        let text: String
    }

    static func text(of content: Any?) -> String {
        if let s = content as? String { return s }
        guard let blocks = content as? [[String: Any]] else { return "" }
        return blocks.compactMap { b -> String? in
            switch b["type"] as? String {
            case "text": b["text"] as? String
            case "tool_use": "[tool_use \(b["name"] as? String ?? "")]"
            case "tool_result": "[tool_result] " + text(of: b["content"])
            default: nil  // slike, thinking …
            }
        }.joined(separator: "\n")
    }

    /// Samo user/assistant: Claude Code med sporočila vriva tudi `system` (okolje, datum …),
    /// ki se spreminjajo in niso del pogovora.
    static func turns(_ body: [String: Any]) -> [Turn] {
        ((body["messages"] as? [[String: Any]]) ?? []).filter { ["user", "assistant"].contains($0["role"] as? String) }.map {
            Turn(role: $0["role"] as? String ?? "", text: text(of: $0["content"]).trimmingCharacters(in: .whitespacesAndNewlines))
        }
    }

    /// Ključ transkripta: ista zgodovina v isti zunanji seji → ista notranja seja.
    static func key(_ turns: some Collection<Turn>, scope: String) -> String {
        var h = SHA256()
        h.update(data: Data(scope.utf8))
        for t in turns { h.update(data: Data("\u{1}\(t.role)\u{2}\(t.text)".utf8)) }
        return h.finalize().map { String(format: "%02x", $0) }.joined()
    }

    /// Nova notranja seja dobi dosedanji pogovor kot kontekst.
    static func prompt(history: some Collection<Turn>, last: Turn) -> String {
        guard !history.isEmpty else { return last.text }
        let past = history.map { "\($0.role == "assistant" ? "Assistant" : "User"): \($0.text)" }.joined(separator: "\n\n")
        return "Earlier conversation (continued from another session):\n\n\(past)\n\n---\n\n\(last.text)"
    }

    /// Nastavljena pot ali, če je prazna, samodejno najdena.
    static func executable(_ configured: String) async -> String? {
        configured.isEmpty ? await Detected.path("claude") : [(configured as NSString).expandingTildeInPath].first { FileManager.default.isExecutableFile(atPath: $0) }
    }

    /// Ali je datoteka res Claude Code: izvršljiva in `--version` izpiše »Claude Code«.
    /// Vrne različico ali razlog zavrnitve (v angleščini; vmesnik ga prikaže kot je).
    public static func validate(_ path: String) -> Result<String, ValidationError> {
        let path = (path as NSString).expandingTildeInPath
        guard FileManager.default.fileExists(atPath: path) else { return .failure(.init("File does not exist")) }
        guard FileManager.default.isExecutableFile(atPath: path) else { return .failure(.init("File is not executable")) }
        let p = Process()
        p.executableURL = URL(fileURLWithPath: path)
        p.arguments = ["--version"]
        let out = Pipe()
        p.standardOutput = out
        p.standardError = out
        p.standardInput = FileHandle.nullDevice
        guard (try? p.run()) != nil else { return .failure(.init("Cannot run file")) }
        let killer = Native.KillTimer(after: 5) { Native.killTree(p.processIdentifier, pipes: [out.fileHandleForReading]) }  // #73: tudi vnuk s cevjo; own thread (#109), not the dispatch pool
        let text = String(decoding: out.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
            .trimmingCharacters(in: .whitespacesAndNewlines)
        killer.cancel()
        guard text.contains("Claude Code") else { return .failure(.init("Not a Claude Code executable")) }
        return .success(text.split(whereSeparator: \.isNewline).last.map(String.init) ?? text)
    }

    /// Vgrajena orodja te različice Claude Code: prva vrstica `claude -p` (init) jih našteje, nato proces ustavimo,
    /// še preden pošlje zahtevo modelu.
    public static func availableTools(_ configured: String) async -> [String] {
        guard let exe = await executable(configured) else { return [] }
        return await offPool {
            let p = Process()
            p.executableURL = URL(fileURLWithPath: exe)
            p.arguments = ["-p", "x", "--model", "haiku", "--output-format", "stream-json", "--verbose", "--tools", "default",
                           "--setting-sources", "", "--strict-mcp-config", "--no-session-persistence"]
            p.currentDirectoryURL = FileManager.default.temporaryDirectory
            let out = Pipe()
            p.standardOutput = out
            p.standardError = FileHandle.nullDevice
            p.standardInput = FileHandle.nullDevice
            guard (try? p.run()) != nil else { return [] }
            // #73: drevo (tudi vnuk s cevjo), ne le claude: sicer branje spodaj obvisi
            let killer = Native.KillTimer(after: 15) { Native.killTree(p.processIdentifier, pipes: [out.fileHandleForReading]) }  // own thread (#109), not the dispatch pool
            defer { killer.cancel(); Native.killTree(p.processIdentifier, pipes: [out.fileHandleForReading]) }
            var line = Data()
            while let b = try? out.fileHandleForReading.read(upToCount: 1), let c = b.first, c != 10 { line.append(c) }
            let tools = (try? JSONSerialization.jsonObject(with: line) as? [String: Any])?["tools"] as? [String]
            return (tools ?? []).sorted()
        }
    }

    public struct ValidationError: Error, LocalizedError {
        public let message: String
        init(_ m: String) { message = m }
        public var errorDescription: String? { message }
    }

    /// `command -v claude` v uporabnikovi prijavni lupini (njegov PATH), nato običajna mesta namestitve.
    /// Za nastavitve (glavna nit); router: `await executable("")`.
    public static var detected: String? { Detected.pathNow("claude") }

    /// `command -v <name>` v prijavni lupini, nato običajna mesta namestitve.
    static func locate(_ name: String, also extra: [String] = []) -> String? {
        let shell = ProcessInfo.processInfo.environment["SHELL"] ?? "/bin/zsh"
        let p = Process()
        p.executableURL = URL(fileURLWithPath: shell)
        p.arguments = ["-lic", "command -v \(name)"]
        let out = Pipe()
        p.standardOutput = out
        p.standardError = FileHandle.nullDevice
        p.standardInput = FileHandle.nullDevice
        var found: [String] = []
        if (try? p.run()) != nil {
            let text = String(decoding: out.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
            found = text.split(whereSeparator: \.isNewline).map(String.init).filter { $0.hasPrefix("/") }.reversed()
        }
        let home = NSHomeDirectory()
        let candidates = found + ["\(home)/.local/bin/\(name)", "/opt/homebrew/bin/\(name)", "/usr/local/bin/\(name)"] + extra
        return candidates.first { FileManager.default.isExecutableFile(atPath: $0) }
    }

    static func expand(_ path: String) -> String {
        URL(fileURLWithPath: (path as NSString).expandingTildeInPath).standardizedFileURL.resolvingSymlinksInPath().path
    }

    /// Delovna mapa mora obstajati in biti pod dovoljenimi korenskimi mapami, nikoli v Scratch (privzeti ali `scratch`:
    /// tam so kopije drugih naprav in stanje agentov, ki ga peskovniki skrijejo; R3) in se ne prekriva s paketom Copilot.
    /// Kanonični poti (realpath, tudi »/private«), da povezava nikjer v poti ne pelje ven.
    static func resolveCwd(_ raw: String?, roots: [String], scratch: URL? = nil) -> URL? {
        guard let raw, !raw.isEmpty, let path = Sync.real(URL(fileURLWithPath: expand(raw)))?.path else { return nil }
        var isDir: ObjCBool = false
        guard FileManager.default.fileExists(atPath: path, isDirectory: &isDir), isDir.boolValue else { return nil }
        let allowed = roots.compactMap { Sync.real(URL(fileURLWithPath: expand($0)))?.path }
            .filter { $0 != "/" }
        guard allowed.contains(where: { path == $0 || path.hasPrefix($0 + "/") }) else { return nil }
        let hidden = RouterConfig.hiddenScratch(scratch)
        guard !hidden.contains(where: { path == $0 || path.hasPrefix($0 + "/") }) else { return nil }
        guard !RouterConfig.overlapsCopilotCache(path), !RouterConfig.overlapsCoreFolder(path) else { return nil }  // #26 (N2): ne paket Copilot ali mapa z njim; #106: ne podatki jedra
        return URL(fileURLWithPath: path, isDirectory: true)
    }
}

/// Orodja nameščenega Claude Code (za --allowedTools), enkrat na izvršljivo datoteko.
actor ToolList {
    private var cache: [String: [String]] = [:]
    func get(_ executable: String) async -> [String] {
        if let t = cache[executable] { return t }
        let t = await ClaudeCLI.availableTools(executable)
        if !t.isEmpty { cache[executable] = t }
        return t
    }
}

/// Zunanja seja (ključ transkripta) → notranja `claude` seja. Ob ponovnem zagonu se izgubi;
/// takrat nova seja dobi pogovor kot kontekst.
actor SessionRegistry {
    private var map: [String: String] = [:]
    func get(_ key: String) -> String? { map[key] }
    func set(_ key: String, _ id: String) {
        if map.count > 2000 { map.removeAll() }  // ponytail: grobo čiščenje, LRU ko bo treba
        map[key] = id
    }
}

/// Pretvori `claude -p --output-format stream-json` v en Anthropic odgovor z enim besedilnim blokom.
struct StreamTranslator {
    let model: String
    let messageID = "msg_" + UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
    private(set) var text = ""
    private(set) var resultError: String?
    private(set) var step: String?  // zadnje orodje agenta, npr. »Read docs/x.md« (za Activity)
    var usage: [String: Any] = [:]
    var stop = "end_turn"  // stop_reason (Foundry Local: max_tokens pri length)

    func start() -> [Data] {
        [Self.sse("message_start", ["type": "message_start", "message": [
            "id": messageID, "type": "message", "role": "assistant", "model": model, "content": [Any](),
            "stop_reason": NSNull(), "stop_sequence": NSNull(), "usage": ["input_tokens": 0, "output_tokens": 0],
         ] as [String: Any]]),
         Self.sse("content_block_start", ["type": "content_block_start", "index": 0, "content_block": ["type": "text", "text": ""]])]
    }

    mutating func feed(_ line: Data) -> [Data] {
        guard let obj = try? JSONSerialization.jsonObject(with: line) as? [String: Any] else { return [] }
        switch obj["type"] as? String {
        case "stream_event":
            guard obj["parent_tool_use_id"] == nil || obj["parent_tool_use_id"] is NSNull,  // dogodki notranjih podagentov
                  let ev = obj["event"] as? [String: Any] else { return [] }
            switch ev["type"] as? String {
            case "message_start" where !text.isEmpty && !text.hasSuffix("\n"):
                return [emit("\n\n")]
            case "content_block_start":
                if let b = ev["content_block"] as? [String: Any], b["type"] as? String == "tool_use" {
                    return [emit("\(text.isEmpty || text.hasSuffix("\n") ? "" : "\n")⏺ \(b["name"] as? String ?? "tool")\n")]
                }
            case "content_block_delta":
                if let d = ev["delta"] as? [String: Any], d["type"] as? String == "text_delta", let t = d["text"] as? String {
                    return [emit(t)]
                }
            default: break
            }
        case "assistant":  // celotno sporočilo z vhodi orodij (le glavni agent)
            guard obj["parent_tool_use_id"] == nil || obj["parent_tool_use_id"] is NSNull else { return [] }
            for b in ((obj["message"] as? [String: Any])?["content"] as? [[String: Any]]) ?? [] where b["type"] as? String == "tool_use" {
                let input = b["input"] as? [String: Any] ?? [:]
                let arg = ["command", "file_path", "pattern", "path", "url", "query", "description"].lazy.compactMap { input[$0] as? String }.first ?? ""
                step = "\(b["name"] as? String ?? "tool") \(arg.prefix(120))".trimmingCharacters(in: .whitespaces)
            }
        case "result":
            usage = obj["usage"] as? [String: Any] ?? [:]
            if obj["is_error"] as? Bool == true || obj["subtype"] as? String != "success" {
                resultError = (obj["result"] as? String) ?? (obj["subtype"] as? String) ?? "claude error"
            }
        default: break
        }
        return []
    }

    func finish() -> [Data] {
        // input_tokens šele iz rezultata CLI (message_start ima 0): tudi v message_delta, kot API, za zgodovino sej
        let out = (usage["output_tokens"] as? Int) ?? 0, input = (usage["input_tokens"] as? Int) ?? 0
        return [Self.sse("content_block_stop", ["type": "content_block_stop", "index": 0]),
                Self.sse("message_delta", ["type": "message_delta",
                                           "delta": ["stop_reason": stop, "stop_sequence": NSNull()] as [String: Any],
                                           "usage": ["input_tokens": input, "output_tokens": out]]),
                Self.sse("message_stop", ["type": "message_stop"])]
    }

    func message() -> [String: Any] {
        ["id": messageID, "type": "message", "role": "assistant", "model": model,
         "content": [["type": "text", "text": text]], "stop_reason": stop, "stop_sequence": NSNull(),
         "usage": ["input_tokens": (usage["input_tokens"] as? Int) ?? 0, "output_tokens": (usage["output_tokens"] as? Int) ?? 0]]
    }

    mutating func emit(_ s: String) -> Data {
        text += s
        return Self.sse("content_block_delta", ["type": "content_block_delta", "index": 0, "delta": ["type": "text_delta", "text": s]])
    }

    /// #131: a ping plus an empty text delta (adds nothing to the reply). Claude Code abandons a streamed request after ~300 s
    /// without a real model event (CLAUDE_STREAM_IDLE_TIMEOUT_MS, minimum 300000); pings alone do not count. Only after start().
    static var keepalive: Data {
        sse("ping", ["type": "ping"]) + sse("content_block_delta", ["type": "content_block_delta", "index": 0, "delta": ["type": "text_delta", "text": ""]])
    }

    static func sse(_ event: String, _ obj: [String: Any]) -> Data {
        let json = (try? JSONSerialization.data(withJSONObject: obj, options: [.withoutEscapingSlashes])) ?? Data("{}".utf8)
        return Data("event: \(event)\ndata: ".utf8) + json + Data("\n\n".utf8)
    }
}

extension Router {
    static let sessions = SessionRegistry()
    static let shares = ShareHub()
    static let codexSessions = SessionRegistry()

    /// --minigw-ro: registrirana mapa le za branje ali glava x-claude-mini-ro (minigw brez deljenja, npr. prehod na istem Macu;
    /// pri vgnezdenem klicu jo nastavi AgentRun iz klicatelja).
    static let readOnlyWorktree = "Worktree mode cannot be read-only (--minigw-ro): use direct or sync"  // L2: kot v Go

    static func isReadOnly(_ req: HTTPRequest) async -> Bool {
        if req.header("x-claude-mini-ro") == "1" { return true }
        return await shares.isReadOnly(session: req.header("x-claude-mini-session") ?? "")
    }

    /// Navodilo agentu za priklopljeno mapo odjemalca (macOS, Windows ali Linux).
    /// `gits`: .git vseh klonov (vrhnji prvi; B: ugnezdeni poimenovani z ukazom za commit v njih, kot Go nestedClonesNote).
    static func nestedClonesNote(_ gits: [String]) -> String {
        guard gits.count > 1 else { return "" }
        return " These nested repositories and submodules are their own clones on the same branch, and their changes come back too: "
            + gits.dropFirst().map { String($0.dropLast(5)) }.joined(separator: ", ") + ". Plain git here works on the top repository; git run in one of these folders"
            + " (cd <path> && git … or git -C <path> …) works in that one. Changes you leave uncommitted there are committed for you."
    }

    /// `shell`: the agent can run commands (Claude without "Allow local tools" and Copilot cannot); the git sentence comes from GitNote (#112).
    static func mountNote(_ clientCwd: String, _ shared: URL, readOnly: Bool, synced: Bool = false, branch: String? = nil, gits: [String] = [], shell: Bool = true, gitClosed: Bool = false) -> String {
        let base = mountNoteBase(clientCwd, shared, readOnly: readOnly, synced: synced, branch: branch, gits: gits)
        let git = GitNote.text(mode: branch != nil ? "worktree" : synced ? "sync" : gitClosed ? "direct-closed" : "direct", shell: shell, readOnly: readOnly)
        return git.isEmpty ? base : base + " " + git
    }

    private static func mountNoteBase(_ clientCwd: String, _ shared: URL, readOnly: Bool, synced: Bool, branch: String?, gits: [String]) -> String {
        if let branch, readOnly {  // worktree, agent brez pisanja
            return "The user's folder \(clientCwd) (on their computer, a git repository) is a clone here at \(shared.path), your working"
                + " directory, read-only for you: do not try to create, change or delete files in it. Map paths under \(clientCwd) to it."
                + " Nothing goes back to the user, so give your answer in your reply."
        }
        if let branch {
            return "The user's folder \(clientCwd) (on their computer, a git repository) is a clone here at \(shared.path), your working"
                + " directory, on branch \(branch). Map paths under \(clientCwd) to it. Commit your work on this branch; changes you leave"
                + " uncommitted are committed for you at the end. The branch goes back to the user's repository; their files are not changed."
                + " Build output (.build, target, DerivedData) is never committed." + Self.nestedClonesNote(gits)
                + Self.depsNote(Worktree.deps(gits.first.map { URL(fileURLWithPath: $0).deletingLastPathComponent() } ?? shared).path)
                + " Maven builds work here; swift build and xcodebuild may fail in this sandbox: then tell the user to build with minigw run."
        }
        return (synced ? "The user's folder \(clientCwd) (on their computer) is synced here as \(shared.path), your working directory: a local copy"
            + (readOnly ? "" : " whose changed source files are copied back to the user when you finish") + ". Map paths under \(clientCwd) to it."
            : "The user's folder \(clientCwd) (on their computer) is mounted here as \(shared.path), your working directory. Map paths under \(clientCwd) to it.")
            + (readOnly ? " The folder is shared read-only: do not try to create, change or delete files in it."
                + " Open SQLite databases with the URI file:<path>?mode=ro&immutable=1 (no journal or lock files)." : "")
    }
    /// #67 (kot Go depsNote): kam gredo odvisnosti in repozitoriji agenta. `sandboxed`: ukazi agenta nosijo oznako peskovnika
    /// (na Macu vsi pišoči agenti: Claude, Codex, Copilot).
    /// Recepti z dobesedno potjo: Claude Code v -p zavrne ukaz s spremenljivko, ki je ne more preveriti vnaprej.
    static func depsNote(_ deps: String, sandboxed: Bool = true) -> String {
        " Dependencies and repositories you create go to $MINIGW_DEPS (\(deps)), kept for this conversation; "
            + (sandboxed ? "git init and git clone work only there." : "git init and git clone are not available on this gateway (no sandbox).")
            + " CMake: -DFETCHCONTENT_BASE_DIR=\"\(deps)/cmake\". SwiftPM: swift build --scratch-path \"\(deps)/swiftpm\"."
            + " Xcode: -clonedSourcePackagesDirPath \"\(deps)/spm\" -derivedDataPath \"\(deps)/DerivedData\"."
            + " Use these paths as written, not $MINIGW_DEPS in a command."
            + " Maven, Go, npm, pip, Cargo and Gradle caches are already set."
    }
    static let toolList = ToolList()
    /// The Copilot package cache (the rules deny Edit there too): literal and real path, in the kernel profile's hidden list.
    static var copilotCacheDenied: [String] { [RouterConfig.copilotCache.path, Sync.real(RouterConfig.copilotCache)?.path].compactMap { $0 } }

    /// Naslov tega routerja za lokalni mount_webdav.
    var localBase: String {
        let h = config.host == "0.0.0.0" || config.host == "::" || config.host.isEmpty ? "127.0.0.1" : config.host
        return "http://\(h.contains(":") ? "[\(h)]" : h):\(config.port)"
    }

    func runCLI(_ req: HTTPRequest, body: [String: Any], cliModel: String, chatOnly: Bool,
                rid: String, writer: ResponseWriter) async -> Int {
        let cfg = config.claudeCLI
        let tools = (body["tools"] as? [Any])?.isEmpty == false
        // Zahteve brez orodij (naslov seje, povzetki, claude-chat-*) so pogovor; z orodji so agent v mapi seje.
        let agent = tools && !chatOnly

        let all = ClaudeCLI.turns(body)
        guard let last = all.last, last.role == "user" else {
            return await error(400, "invalid_request_error", "Last message must be from the user", rid: rid, writer: writer)
        }
        let history = all.dropLast()

        // N9: besedilo naprave je vnos uporabnika claude -p: brez ukazov s poševnico (/config piše nastavitve lastnika
        // prehoda) in brez »@pot« (CLAUDE_CODE_DISABLE_FILE_MENTIONS spodaj: priložil bi datoteko prehoda mimo peskovnika)
        var checked = AllowedFolders.Checked()
        var args = ["-p", "--disable-slash-commands", "--output-format", "stream-json", "--include-partial-messages", "--verbose",
                    "--model", cliModel, "--strict-mcp-config"]
        let cwd: URL
        var prompt = last.text
        var sessionID: String?
        var registryKey: String?
        var sharedDir: URL?
        var editOffNote: String?  // T5: restricted run in a folder whose path cannot go into a rule
        var restricted = false  // 0.6.0: no "Allow local tools", no worktree: the kernel layer (ClaudeSeatbelt) goes under the tool rules
        var readOnly = false
        var directGit = false  // 0.7.0: the session folder is the mount of a remote client in direct mode (agentArgs)

        if agent {
            // Mapa odjemalca (minigw na drugem Macu) ima prednost pred enako potjo na tem Macu.
            let clientCwd = req.header("x-claude-mini-cwd")
            let shared = await Self.shares.mount(session: req.header("x-claude-mini-session") ?? "", cwd: clientCwd, base: localBase,
                                                 wait: req.header("x-claude-mini-share") == "1", device: req.device?.id,
                                                 roots: checkedRoots, scratch: config.scratchURL, writes: true)
            let synced = await Self.shares.isSync(session: req.header("x-claude-mini-session") ?? "")
            let tree = await Self.shares.worktree(session: req.header("x-claude-mini-session") ?? "")
            let direct = await Self.shares.commitsAllowed(session: req.header("x-claude-mini-session") ?? "")  // 0.7.1: the client opens commits (no tracked symbolic links); unknown = closed
            let directMount = await Self.shares.isDirect(session: req.header("x-claude-mini-session") ?? "")
            directGit = shared != nil && !synced && tree == nil && direct
            let cap = await capped(req, kind: "claude")  // #45: način seje nad omejitvijo → le branje
            readOnly = await Self.isReadOnly(req) || cap != nil
            Self.runBranch?.readOnly = readOnly  // #46a
            if readOnly, tree != nil { return await error(400, "invalid_request_error", Self.readOnlyWorktree, rid: rid, writer: writer) }  // R4: tudi vprašani (kot Go)
            if let t = tree, Worktree.grantDirs(root: t.root) == nil {  // #67 H1: pred peskovnikom
                return await error(503, "api_error", Worktree.unsafeFolders, rid: rid, writer: writer)
            }
            if let shared, let clientCwd {
                args += ["--append-system-prompt", Self.mountNote(clientCwd, shared, readOnly: readOnly, synced: synced, branch: tree?.branch, gits: tree?.gits ?? [], shell: cfg.allowLocalTools && !cfg.disabledTools.contains("Bash"), gitClosed: directMount && !directGit)]
            }
            guard let dir = shared ?? (synced ? nil : ClaudeCLI.resolveCwd(clientCwd, roots: checkedRoots, scratch: config.scratchURL)) else {
                if let why = await Self.shares.takeRefusal() {  // zaklep pisanja
                    return await error(why.status, "invalid_request_error", why.message, rid: rid, writer: writer)
                }
                if synced, Task.isCancelled { return 499 }  // Claude Code je prekinil med čakanjem na prenos
                if synced { return await error(502, "api_error", "Syncing \(clientCwd ?? "the folder") to the gateway failed (see minigw output)", rid: rid, writer: writer) }
                return await error(400, "invalid_request_error",
                                   "cwd_unavailable: folder \(req.header("x-claude-mini-cwd") ?? "(none)") does not exist on this Mac or is outside the allowed folders",
                                   rid: rid, writer: writer)
            }
            cwd = dir
            if tree == nil, !readOnly { editOffNote = cfg.editToolsOffNote(cwd: dir.path) }  // not for a read-only run (it has no edit tools)
            sharedDir = shared
            guard let scope = await conversationScope("cli", [req.header("x-claude-mini-session") ?? "", dir.path], project: Self.reqState?.project) else {
                return await projectDown(rid: rid, writer: writer)  // 0.6.0: + user, project, epoch
            }
            registryKey = scope
            if let existing = await Self.sessions.get(ClaudeCLI.key(history, scope: scope)) {
                args += ["--resume", existing]
                sessionID = existing
            } else {
                let id = UUID().uuidString.lowercased()
                args += ["--session-id", id]
                sessionID = id
                prompt = ClaudeCLI.prompt(history: history, last: last)
            }
            if tree == nil, !readOnly, !cfg.allowLocalTools, let why = cfg.restrictedProblem(mode: false, folders: false) {  // a stored configuration of an older version; --minigw-ro filters (readOnlyTools: as before, Bash was never in it)
                return await error(400, "invalid_request_error", "claude \(why)", rid: rid, writer: writer)
            }
            let allTools = cfg.allowLocalTools || tree != nil ? await Self.toolList.get(cfg.executable) : []
            restricted = tree == nil && !cfg.allowLocalTools
            if tree == nil { checked = allowedFolders.checked(cfg.allowedRoots, scratch: config.scratchURL) }  // A2: also a cwd that is an allowed root is opened and verified at launch
            args += (tree.map { cfg.worktreeArgs(root: $0.root, maven: $0.maven, cwd: dir, allTools: allTools, network: config.worktreeNetwork,
                                                 scratch: config.scratchURL, read: $0.read, gits: $0.gits) }
                     ?? cfg.agentArgs(cwd: dir, allTools: allTools, scratch: config.scratchURL, readOnly: readOnly, folders: allowedFolders, checkedPaths: checked.paths(without: dir), directGit: directGit))  // the cwd itself is in the arguments already
                + ["--setting-sources", shared == nil ? cfg.settingSources : ""]  // hooki iz mape odjemalca ne tečejo tukaj
        } else {
            cwd = config.scratch("chat")
            try? FileManager.default.createDirectory(at: cwd, withIntermediateDirectories: true)
            prompt = ClaudeCLI.prompt(history: history, last: last)
            args += ["--tools", "", "--no-session-persistence", "--setting-sources", ""]
            if let system = Self.systemText(body["system"]), !system.isEmpty { args += ["--system-prompt", system] }
        }

        let stream = body["stream"] as? Bool == true
        var t = StreamTranslator(model: body["model"] as? String ?? cliModel)
        var headSent = false
        func send(_ chunks: [Data]) async throws {
            guard stream, !chunks.isEmpty else { return }
            try await writer.write(chunks.reduce(Data(), +))
        }

        let run = agent ? await startAgentRun(req, kind: "claude", dir: sharedDir, readOnly: readOnly) : nil
        defer { run?.stop() }
        let gitexec = config.scratch("gitexec")  // N9: ovoj git v klonu (Worktree.claudeEnv), berljiv v peskovniku
        if agent {  // #69: navodilo vedno; branje minigw in ovoja git kot doslej le s stikalom ali za vprašanega agenta
            // #67 (Air): ovoj git (gitexec/bin/git prvi na PATH, exec-path) v klonu vedno, sicer peskovnik ne izvede ovoja
            // (git z drugega PATH, exec-path v gitexec neberljiv: remote-https, CMake GIT_EXECUTABLE)
            let read = (askOthers("claude") || AgentRun.current != nil || Self.reqState?.project != nil ? [Self.minigwExe] + (run.map { [$0.authFile.path] } ?? []) : [])
                + (await Self.shares.worktree(session: req.header("x-claude-mini-session") ?? "") != nil ? [gitexec.path] : [])
            args = Self.withNote(args, agentNote("claude") + (editOffNote.map { "\n\n" + $0 } ?? ""), read: read)
        }
        guard let exe = await ClaudeCLI.executable(cfg.executable) else {
            return await error(503, "api_error", cfg.executable.isEmpty ? "claude not found; set its path in Mini Gateway settings"
                                                                         : "claude not found at \(cfg.executable)", rid: rid, writer: writer)
        }
        // 0.6.0: the restricted run goes under a Seatbelt profile (second layer, kernel-enforced; the tool rules above stay). The run's private temp folder lives in
        // Scratch/tmp (run-<rid>: the cleanup of `minigw run` removes it at the next start too). A failed self-check (ClaudeSeatbelt: claude does not run under the profile):
        // the rules alone, said in the log, status and Settings. A profile that cannot be built for this run refuses the run.
        var launch = (exe, args)
        var confinedTmp: URL?
        var confinedPath: String?
        var keepTmp = false  // the tree could not be stopped: the folder stays for the start-up cleanup
        var envFileToRemove: URL?  // #187: CLAUDE_ENV_FILE of the run
        defer { if let f = envFileToRemove { try? FileManager.default.removeItem(at: f) } }
        defer { if let t = confinedTmp, !keepTmp { try? FileManager.default.removeItem(at: t) } }
        if restricted {
            let tmpBase = config.scratch("tmp")
            if await Self.claudeSeatbelt.ensure(exe: exe, tmpBase: tmpBase, cacheFile: config.scratch("cache").appendingPathComponent("claude-seatbelt.json")) {
                let tmp = tmpBase.appendingPathComponent("run-" + rid, isDirectory: true)
                let grants = ClaudeSeatbelt.grants(args: args)
                let canon = { (p: String) in Sync.real(URL(fileURLWithPath: p))?.path ?? p }
                if (try? FileManager.default.createDirectory(at: tmp, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])) != nil {
                    confinedTmp = tmp
                }
                // The profile for this run cannot be built (the temp folder, or a path that is not canonical any more: swapped for a link): the run is refused, not run on the rules alone;
                // a failed self-check (claude does not run under the profile at all) is the case that falls back, and says so in status and Settings.
                guard let tmpReal = confinedTmp.flatMap({ Sync.real($0)?.path }), let real = Sync.real(URL(fileURLWithPath: exe))?.path,
                      let profile = Native.claudeRestrictedProfile(session: canon(cwd.path), folders: grants.folders.map(canon), writable: grants.writable && !readOnly,
                                                                   tmp: tmpReal, exe: real, hidden: RouterConfig.hiddenScratch(config.scratchURL) + RouterConfig.agentDenied(kind: "claude", scratch: config.scratchURL) + Self.copilotCacheDenied,
                                                                   folderSettings: ClaudeCLIConfig.readsFolderSettings(grants.sources), userSettings: ClaudeCLIConfig.sourceEntries(grants.sources).contains("user"),
                                                                   sessionID: grants.sessionID, denyPorts: [Int(config.port)]) else {
                    Self.log.error("\(rid, privacy: .public) claude: the system sandbox profile for this run could not be built: the run is refused")
                    return await error(503, "api_error", "claude: cannot prepare the system sandbox for this run (a folder changed into a link or has a control character in its name, or its temporary folder cannot be made): start a new conversation", rid: rid, writer: writer)
                }
                launch = ("/usr/bin/sandbox-exec", ["-p", profile, exe] + args)
                confinedPath = tmpReal
            }
        }
        let crash = CrashGuard(dir: config.scratch("tmp"))  // #195: claude (and its sandbox wrapper) starts under the crash guard
        let guarded = crash.wrap(launch.0, launch.1)
        let p = Process()
        p.executableURL = URL(fileURLWithPath: guarded.exe)
        p.arguments = guarded.args
        p.currentDirectoryURL = cwd
        var env = AgentEnv.environment(owner: AgentEnv.names(config.agentEnv))  // #125: the allowlist, then what the gateway sets below
        for k in env.keys where k.hasPrefix("ANTHROPIC_") || k.hasPrefix("CLAUDE_CODE_") || k == "CLAUDECODE" || Worktree.sandboxMarkers.contains(k) {
            env[k] = nil  // sicer bi notranji claude klical nazaj ta router; #67: harness ni v peskovniku
        }
        env["PATH"] = (env["PATH"].map { $0 + ":" } ?? "") + "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
        if agent, let t = await Self.shares.worktree(session: req.header("x-claude-mini-session") ?? "") {
            guard let tenv = Worktree.claudeEnv(root: t.root, maven: t.maven, gitexec: gitexec, gits: t.gits, agent: "claude", path: env["PATH"] ?? "") else {
                return await error(503, "api_error", "Cannot prepare git for the agent's clone (git --exec-path): use sync", rid: rid, writer: writer)
            }
            env.merge(tenv) { $1 }
            guard let link = Worktree.makeTmpLink(t.root) else {  // #67: kratka pot, podatki pod Scratch; brez nje ne v /tmp
                return await error(503, "api_error", "Cannot prepare Claude Code's temporary folder link in /private/tmp/mgw-\(getuid()) (it must be a private folder of the gateway user): start a new conversation",
                                   rid: rid, writer: writer)
            }
            env["CLAUDE_CODE_TMPDIR"] = link
            env["MINIGW_NETWORK_OFF"] = Worktree.networkOff("claude", config)  // #67: ovoj git
        } else if agent {  // direct and sync: Bash runs in the sandbox without the home folder (git cannot read ~/.gitconfig)
            // #187: the harness gets no repository (M1: with local tools off too), its Bash gets it back through this file (a gateway file under Scratch/tmp, gone with the run)
            if cfg.allowLocalTools {
                // L3: a random name, mode 0600, never over an existing file or link (O_EXCL, as .withoutOverwriting)
                let envFile = config.scratch("tmp").appendingPathComponent("claude-env-\(rid)-\(UUID().uuidString).sh")
                let fd = Darwin.open(envFile.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0o600)
                let script = Data(ClaudeCLIConfig.bashGitEnvScript.utf8)
                let wrote = fd >= 0 && script.withUnsafeBytes { Darwin.write(fd, $0.baseAddress, $0.count) } == script.count
                if fd >= 0 { Darwin.close(fd); envFileToRemove = envFile }
                guard wrote else {
                    return await error(503, "api_error", "Cannot prepare the git environment of Claude CLI's commands: start a new conversation", rid: rid, writer: writer)
                }
            }
            env = ClaudeCLIConfig.harnessEnv(env, mount: directGit, cwd: cwd, envFile: envFileToRemove?.path)
        }
        for k in ["MINIGW_AGENT_URL", "MINIGW_AGENT_AUTH_FILE"] { env[k] = run?.env[k] }
        env["CLAUDE_CODE_DISABLE_FILE_MENTIONS"] = "1"
        if let tmp = confinedPath { env = ClaudeSeatbelt.confinedEnvironment(env, tmp: tmp) }  // an allow list: the gateway's environment may hold secrets
        p.environment = env
        let stdin = Pipe(), stdout = Pipe(), stderr = Pipe()
        p.standardInput = stdin
        p.standardOutput = stdout
        p.standardError = stderr
        let exit = ExitWaiter(), pipes = [stdout.fileHandleForReading, stderr.fileHandleForReading], dirs = await Self.shares.runDirs()
        p.terminationHandler = { p in  // waitUntilExit brez run loopa lahko obvisi
            exit.done(p.terminationStatus)
            let g = p.processIdentifier  // #73: 2 s po koncu drevo (tudi vnuk s cevjo) ven, da se branje konča
            Thread { Thread.sleep(forTimeInterval: 2); Native.killTree(g, pipes: pipes) }.start()
        }

        do {
            let held = try checked.open()
            defer { for handle in held { try? handle.close() } }
            dispatched("claude")  // the claude process is about to start (usage event)
            try p.run()
            run?.started(p.processIdentifier)
        } catch {
            return await self.error(500, "api_error", "Cannot start claude: \(error.localizedDescription)", rid: rid, writer: writer)
        }
        AgentCount.running.add(1, ordering: .relaxed)
        defer { AgentCount.running.subtract(1, ordering: .relaxed) }
        try? stdin.fileHandleForWriting.write(contentsOf: Data(prompt.utf8))
        try? stdin.fileHandleForWriting.close()
        let errTask = Task { await offPool { (try? stderr.fileHandleForReading.readToEnd()).flatMap { String(data: $0.suffix(4000), encoding: .utf8) } ?? "" } }  // a read until the process ends: not on a pool thread (one per core) for the whole run

        var pinger: Task<Void, Never>?
        do {
            try await withTaskCancellationHandler {
                if stream {
                    try await writer.write(HTTPResponse.head(status: 200, headers: [
                        ("Content-Type", "text/event-stream"), ("Cache-Control", "no-cache"), ("request-id", rid), ("x-should-retry", "false"),
                    ]))
                    headSent = true
                    try await send(t.start())
                    pinger = Task {  // notranji agent lahko dolgo dela brez dogodkov
                        while !Task.isCancelled {
                            try? await Task.sleep(for: .seconds(15))
                            if Task.isCancelled { break }
                            try? await writer.write(StreamTranslator.keepalive)
                        }
                    }
                }
                for try await line in stdout.fileHandleForReading.bytes.lines {
                    let before = t.step
                    try await send(t.feed(Data(line.utf8)))
                    if let s = t.step, s != before { onActivity(.step(id: rid, text: s)) }
                }
            } onCancel: {
                Native.terminateGroup(p.processIdentifier)
            }
        } catch {
            pinger?.cancel()
            Native.terminateGroup(p.processIdentifier)
            _ = await firstOf(Task { await exit.wait() }, within: .seconds(5))  // sync: klon se odstrani šele po koncu agenta
            let pid = p.processIdentifier
            if !(await offPool { Native.killTree(pid, pipes: pipes, dirs: dirs) }) {
                Self.log.error("\(rid, privacy: .public) claude: its processes could not be stopped")
                keepTmp = true
                await Self.shares.abandon()  // #73: klon sync ne gre v kopijo
            }
            _ = crashReport(crash, rid: rid, agent: "claude", session: req.header("x-claude-mini-session") ?? "")
            Self.reqState?.markClientGone()  // a write to the client failed or the request was cancelled
            return headSent ? 200 : 499
        }
        let status = await exit.wait()
        run?.stop()  // I2: vprašanja drugim modelom se končajo pred prevzemom sprememb
        let pid = p.processIdentifier
        let stopped = await offPool { Native.killTree(pid, pipes: pipes, dirs: dirs) }  // #73: finalize (syncBack) le, ko drevesa ni več
        if !stopped { await Self.shares.abandon(); keepTmp = true }  // klon sync ne gre v kopijo
        // sync: spremembe agenta k odjemalcu pred koncem odgovora (Claude Code jih nato že vidi); med tem še ping
        let pullErr = agent && stopped ? await Self.shares.syncBack(session: req.header("x-claude-mini-session") ?? "") : nil  // #82
        pinger?.cancel()
        let errText = await errTask.value

        let breaker = crashReport(crash, rid: rid, agent: "claude", session: req.header("x-claude-mini-session") ?? "")  // #195
        let failure = (stopped ? nil : Native.notStopped(rid)) ?? breaker ?? t.resultError
            ?? (status != 0 && t.text.isEmpty ? (errText.isEmpty ? "claude exited with \(status)" : errText) : nil) ?? pullErr
        if failure == nil, status != 0 { Self.reqState?.fail("exit") }  // exited non-zero but left text: the reply is 200, the run failed
        if let msg = failure {
            Self.log.error("\(rid, privacy: .public) claude failed: \(msg, privacy: .public)")
            let fixed = breaker != nil && msg == breaker  // #195: the gateway's own text, never classified (a program name could make it a "limit")
            Self.reqState?.fail(fixed ? "other" : AgentError.kind(msg))
            let (code, type, text) = fixed ? (502, "api_error", msg) : AgentError.classify(msg)
            // #82: neprevzeto delo agenta je končno (ponovitev bi agenta zagnala znova in spremembe uveljavila dvakrat)
            let final = code == 429 || pullErr != nil || breaker != nil  // #195: the breaker ended the run; a retry would start the same storm
            if !stream { return await error(code, type, "claude: \(text)", rid: rid, extra: final ? [("x-should-retry", "false")] : [], writer: writer) }
            if t.text.isEmpty || !stopped || pullErr != nil || breaker != nil {
                if final { AgentError.note(AgentError.key(req, model: t.model, body: body), "claude: \(text)", status: code) }  // ponovitev brez pretoka
                try? await writer.write(StreamTranslator.sse("error", ["type": "error", "error": ["type": type, "message": "claude: \(text)"]]))
                return code
            }
        }

        if agent, let scope = registryKey, let id = sessionID {
            await Self.sessions.set(ClaudeCLI.key(all + [ClaudeCLI.Turn(role: "assistant", text: t.text.trimmingCharacters(in: .whitespacesAndNewlines))], scope: scope), id)
        }
        AgentError.clear(AgentError.key(req, model: t.model, body: body))  // a success ends the memory of an earlier failure of this request
        if stream {
            try? await send(t.finish())
            return 200
        }
        return await json(200, t.message(), rid: rid, writer: writer)
    }

    /// Navodilo agentu k --append-system-prompt (ali novo) in pot, ki jo sandbox Claude Code sme brati (minigw).
    static func withNote(_ args: [String], _ note: String, read: [String]) -> [String] {
        var a = args
        if let i = a.firstIndex(of: "--append-system-prompt"), i + 1 < a.count { a[i + 1] += "\n\n" + note } else { a += ["--append-system-prompt", note] }
        if let i = a.firstIndex(of: "--settings"), i + 1 < a.count,
           var st = (try? JSONSerialization.jsonObject(with: Data(a[i + 1].utf8))) as? [String: Any],
           var sb = st["sandbox"] as? [String: Any], var fs = sb["filesystem"] as? [String: Any] {
            fs["allowRead"] = (fs["allowRead"] as? [String] ?? []) + read
            sb["filesystem"] = fs; st["sandbox"] = sb
            a[i + 1] = String(decoding: try! JSONSerialization.data(withJSONObject: st, options: [.sortedKeys]), as: UTF8.self)
        }
        return a
    }

    static func systemText(_ system: Any?) -> String? {
        if let s = system as? String { return s }
        if let blocks = system as? [[String: Any]] { return blocks.compactMap { $0["text"] as? String }.joined(separator: "\n\n") }
        return nil
    }
}

/// Počaka na konec procesa prek terminationHandler (deluje tudi, če se je proces že končal).
final class ExitWaiter: @unchecked Sendable {
    private let lock = NSLock()
    private var status: Int32?
    private var waiter: CheckedContinuation<Int32, Never>?

    func done(_ s: Int32) {
        lock.lock()
        if let w = waiter { waiter = nil; lock.unlock(); w.resume(returning: s) } else { status = s; lock.unlock() }
    }

    func wait() async -> Int32 {
        await withCheckedContinuation { c in
            lock.lock()
            if let s = status { lock.unlock(); c.resume(returning: s) } else { waiter = c; lock.unlock() }
        }
    }
}

/// Programi agentov v prijavni lupini uporabnika (`zsh -lic`, sekunde): poiščejo se enkrat, ob zagonu routerja, na svoji niti.
/// Router počaka z `await` (nit bazena Swift concurrency ostane prosta); nastavitve s `pathNow` (glavna nit).
public enum Detected {
    private static let group = DispatchGroup()
    nonisolated(unsafe) private static var paths: [String: String] = [:]  // zapisano enkrat pred group.leave()
    private static let started: Void = {
        group.enter()
        Thread {
            let names = ["claude", "codex", "copilot"], lock = NSLock()
            var found: [String: String] = [:]
            DispatchQueue.concurrentPerform(iterations: names.count) { i in
                let extra = names[i] == "claude" ? ["\(NSHomeDirectory())/.claude/local/claude"] : []
                if let p = ClaudeCLI.locate(names[i], also: extra) { lock.withLock { found[names[i]] = p } }
            }
            paths = found
            group.leave()
        }.start()
    }()

    /// Začne iskanje (ob zagonu routerja).
    public static func start() { started }

    static func path(_ name: String) async -> String? {
        start()
        await withCheckedContinuation { (c: CheckedContinuation<Void, Never>) in group.notify(queue: .global()) { c.resume() } }
        return paths[name]
    }

    /// Blokira klicočo nit, dokler iskanje ne konča: le nastavitve (glavna nit), nikoli v bazenu.
    public static func pathNow(_ name: String) -> String? {
        start()
        group.wait()
        return paths[name]
    }
}
