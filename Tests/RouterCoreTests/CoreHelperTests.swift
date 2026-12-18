import Foundation
import Testing
@testable import RouterCore

// The app's side of the project core: the REAL minigw-core process (built from client/cmd/minigw-core), a temp store, no
// network, nothing of the real app's preferences, Application Support or Keychain. Needs `go` (the project's build tool).

private let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
private let clientDir = repo.appendingPathComponent("client")

/// Runs a tool WITHOUT blocking a thread of the cooperative pool (a blocking `go build` of 10+ s in a test body starves every
/// other async test of the run, which then times out under load): the process ends through its termination handler.
private func run(_ args: [String], in dir: URL, env: [String: String] = [:]) async throws -> String {
    let p = Process()
    p.executableURL = URL(fileURLWithPath: "/usr/bin/env")
    p.arguments = args
    p.currentDirectoryURL = dir
    var e = ProcessInfo.processInfo.environment
    e["PATH"] = (e["PATH"] ?? "/usr/bin:/bin") + ":/opt/homebrew/bin:/usr/local/go/bin"
    e.merge(env) { $1 }
    p.environment = e
    let log = FileManager.default.temporaryDirectory.appendingPathComponent("mgcore-run-\(UUID().uuidString).log").cleanedAtExit()
    FileManager.default.createFile(atPath: log.path, contents: nil)
    let out = try FileHandle(forWritingTo: log)
    p.standardOutput = out; p.standardError = out
    let status: Int32 = try await withCheckedThrowingContinuation { cont in
        p.terminationHandler = { cont.resume(returning: $0.terminationStatus) }
        do { try p.run() } catch { cont.resume(throwing: error) }
    }
    try? out.close()
    let text = (try? String(contentsOf: log, encoding: .utf8)) ?? ""
    try? FileManager.default.removeItem(at: log)
    guard status == 0 else { throw NSError(domain: "run", code: Int(status), userInfo: [NSLocalizedDescriptionKey: args.joined(separator: " ") + ": " + text]) }
    return text
}

private func tempDir(_ name: String) -> URL {
    let u = FileManager.default.temporaryDirectory.appendingPathComponent("mgcore-\(name)-\(UUID().uuidString.prefix(8))", isDirectory: true).cleanedAtExit()
    try? FileManager.default.createDirectory(at: u, withIntermediateDirectories: true)
    return u
}

/// The helper, built once per test run into a temp folder (never into the worktree); concurrent tests await the same build.
actor HelperBuild {  // internal: ProjectRunTests builds the same helper
    static let shared = HelperBuild()
    private var task: Task<URL, Error>?
    func binary() async throws -> URL {
        if let task { return try await task.value }
        let t = Task { () -> URL in
            let out = tempDir("bin").appendingPathComponent("minigw-core")
            _ = try await run(["go", "build", "-o", out.path, "./cmd/minigw-core"], in: clientDir, env: ["CGO_ENABLED": "0"])
            return out
        }
        task = t
        return try await t.value
    }
}

/// The helper built with -tags slowupgrade: it announces an upgrade and waits for <store>/.release-upgrade before it opens the store.
actor SlowHelperBuild {
    static let shared = SlowHelperBuild()
    private var task: Task<URL, Error>?
    func binary() async throws -> URL {
        if let task { return try await task.value }
        let t = Task { () -> URL in
            let out = tempDir("slowbin").appendingPathComponent("minigw-core")
            _ = try await run(["go", "build", "-tags", "slowupgrade", "-o", out.path, "./cmd/minigw-core"], in: clientDir, env: ["CGO_ENABLED": "0"])
            return out
        }
        task = t
        return try await t.value
    }
}

actor MemoryMarks: CoreRevocationMarks {
    var items: [String] = []
    func list() -> [String] { items }
    func add(_ device: String) { if !items.contains(device) { items.append(device) } }
    func clear(_ devices: [String]) { items.removeAll { devices.contains($0) } }
}

/// binary nil = the built helper.
private func helper(_ binary: URL? = nil, store: URL = tempDir("store").appendingPathComponent("core"), marks: MemoryMarks = MemoryMarks(),
                    versions: ClosedRange<Int> = 1...1, backoff: [Double] = [0.05, 0.1, 0.2]) async throws -> CoreHelper {
    try CoreHelper.prepareStoreFolder(store)
    let bin: URL
    if let binary { bin = binary } else { bin = try await HelperBuild.shared.binary() }
    return CoreHelper(binary: bin, store: store, ownerName: "tester", marks: marks, versions: versions, backoff: backoff, requestTimeout: 10)
}

private func fixture(_ name: String) throws -> Data { try Data(contentsOf: clientDir.appendingPathComponent("coreapi/testdata/" + name)) }

private func json(_ r: CoreResponse) -> [String: Any] { (try? JSONSerialization.jsonObject(with: r.body) as? [String: Any]) ?? [:] }

private func adm(_ h: CoreHelper, _ method: String, _ path: String, _ body: String = "") async -> CoreResponse {
    await h.call(context: .admin, request: CoreRequest(method: method, path: path, body: Data(body.utf8)))
}

@Suite(.serialized) struct CoreHelperTests {

    @Test(.blocking) func articleKeyAcceptRequiresAcknowledgementThroughHelper() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        #expect((await adm(h, "PUT", "/bindings/dev-writer", #"{"user":1}"#)).status == 200)
        #expect((await adm(h, "POST", "/projects", #"{"slug":"articles","name":"Articles"}"#)).status == 200)
        #expect((await adm(h, "PUT", "/projects/1/members/1", #"{"role":"developer"}"#)).status == 200)
        let user = await adm(h, "POST", "/users", #"{"name":"Reviewer"}"#)
        let reviewer = try #require((json(user)["user"] as? [String: Any])?["id"] as? Int)
        #expect((await adm(h, "PUT", "/bindings/dev-reviewer", "{\"user\":\(reviewer)}")).status == 200)
        #expect((await adm(h, "PUT", "/projects/1/members/\(reviewer)", #"{"role":"admin"}"#)).status == 200)
        for owner in [false, true] {
            let key = owner ? "Act:1@v1" : "Act:8a@v1"
            let submitted = await h.call(context: CoreContext(kind: .member, device: "dev-writer", approved: true),
                                         request: CoreRequest(method: "POST", path: "/minigw/v1/projects/1/kb/submissions",
                                                              header: ["Idempotency-Key": [key]],
                                                              body: Data("{\"class\":\"structure\",\"title\":\"Article\",\"body\":\"text\",\"articleKey\":\"\(key)\"}".utf8)))
            #expect(submitted.status == 201)
            let id = try #require(json(submitted)["id"] as? Int)
            let context: CoreContext = owner ? .admin : CoreContext(kind: .member, device: "dev-reviewer", approved: true)
            let path = owner ? "/kb/submissions/\(id)" : "/minigw/v1/projects/0/kb/review/\(id)"
            let shown = await h.call(context: context, request: CoreRequest(method: "GET", path: path))
            let hash = try #require(json(shown)["reviewHash"] as? String)
            for ack in [nil, "Act:9@v1", key] as [String?] {
                var fields = ["reviewHash": hash]
                if let ack { fields["articleKey"] = ack }
                let result = await h.call(context: context, request: CoreRequest(method: "POST", path: path + "/accept",
                                                                                body: try JSONSerialization.data(withJSONObject: fields)))
                #expect(result.status == (ack == key ? 200 : 400))
                if ack != key {
                    #expect(String(decoding: result.body, as: UTF8.self).contains("this submission binds article \(key); update minigw to 0.12.3 or newer to accept it"))
                }
            }
        }
    }

    @Test(.blocking) func kbAndGraphPagesThroughHelperParity() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        #expect((await adm(h, "PUT", "/bindings/dev-page", #"{"user":1}"#)).status == 200)
        #expect((await adm(h, "POST", "/projects", #"{"slug":"pages","name":"Pages"}"#)).status == 200)
        #expect((await adm(h, "PUT", "/projects/1/members/1", #"{"role":"developer"}"#)).status == 200)
        let input = try String(contentsOf: clientDir.appendingPathComponent("testdata/graph/pages.ndjson"), encoding: .utf8)
        let payload = Data(input.utf8)
        let begin = await adm(h, "POST", "/projects/1/graph/imports", "{\"revision\":\"r1\",\"size\":\(payload.count)}")
        let upload = try #require(json(begin)["id"] as? String)
        let data = try JSONSerialization.data(withJSONObject: ["data": payload.base64EncodedString()])
        #expect((await adm(h, "PUT", "/projects/1/graph/imports/\(upload)/chunks/0", String(decoding: data, as: UTF8.self))).status == 200)
        var committed = await adm(h, "POST", "/projects/1/graph/imports/\(upload)/commit")
        let deadline = Date().addingTimeInterval(10)
        while committed.status == 202 && Date() < deadline {
            try await Task.sleep(for: .milliseconds(20))
            committed = await adm(h, "GET", "/projects/1/graph/imports/\(upload)")
        }
        #expect(committed.status == 200)
        let saved = Router.agentPeer; Router.agentPeer = { _, _ in false }; defer { Router.agentPeer = saved }
        var config = RouterConfig()
        config.devices = [DeviceConfig(id: "dev-page", name: "page")]
        let router = Router(config: config, token: "tok", secrets: FakeSecrets(values: [:]), core: h)
        let headers = ["Authorization": "Bearer tok", "X-Minigw-Page-Nonce": "abcdefghijklmnopqrstuv",
                       "X-Minigw-Page-Token": "zyxwvutsrqponmlkjihgfe", "X-Minigw-Page-Lang": "sl", "X-Minigw-Page-Graph": "1",
                       "X-Minigw-Page-Event": "session", "X-Not-Allowed": "secret", "Cookie": "secret"]
        let noteBody = Data(#"{"class":"structure","title":"Page note","body":"Page body"}"#.utf8)
        let note = await h.call(context: CoreContext(kind: .member, device: "dev-page", approved: true),
                                request: CoreRequest(method: "POST", path: "/minigw/v1/projects/1/notes",
                                                     header: ["Idempotency-Key": ["page-note"]], body: noteBody))
        let noteID = try #require(json(note)["id"] as? Int)
        let paths = ["/minigw/v1/projects/1/kb/page",
                     "/minigw/v1/projects/1/kb/page/notes/\(noteID)",
                     "/minigw/v1/projects/1/kb/page/graph/search?text=class",
                     "/minigw/v1/projects/1/kb/page/graph/entity?key=repo%3Aone",
                     "/minigw/v1/projects/1/kb/page/graph/impact?key=repo%3Atwo",
                     "/minigw/v1/projects/1/kb/page/graph/trace?key=repo%3Aone&depth=2"]
        for path in paths {
            var q = request("GET", path, headers: headers)
            q.device = Noise.Device(id: "dev-page", name: "page")
            let forwarded = CoreRoutes.memberHeaders(q)
            #expect(Set(forwarded.keys) == Set(["X-Minigw-Page-Nonce", "X-Minigw-Page-Token", "X-Minigw-Page-Lang", "X-Minigw-Page-Graph"]))
            let direct = await h.call(context: CoreContext(kind: .member, device: "dev-page", approved: true),
                                      request: CoreRequest(method: "GET", path: q.path, query: q.query ?? "", header: forwarded))
            let w = FakeWriter(); await router.handle(q, writer: w)
            #expect(w.status == 200 && direct.status == 200)
            #expect(w.text.components(separatedBy: "\r\n\r\n").last == String(decoding: direct.body, as: UTF8.self))
            #expect(w.text.contains("lang=\"sl\"") && w.text.contains("nonce-abcdefghijklmnopqrstuv"))
            #expect(!w.text.contains("<script>") && !w.text.contains("<foreignObject"))
            if path.contains("entity?") { #expect(w.text.contains("&lt;script&gt;")) }
            if path.contains("search?") { #expect(w.text.contains("26 izpuščenih")) }
            var old = q
            old.headers.removeValue(forKey: "x-minigw-page-graph")
            let oldPage = FakeWriter(); await router.handle(old, writer: oldPage)
            #expect(oldPage.status == 200 && oldPage.text.contains("graph views need minigw 0.12.3 or newer"))
            #expect(!oldPage.text.contains("/graph/") && !oldPage.text.contains("<svg"))
            var machine = q
            machine.headers["authorization"] = "MinigwMachine invalid"
            machine.noiseHash = Data([1])
            let refused = FakeWriter(); await router.handle(machine, writer: refused)
            #expect(refused.status == 403)
        }
        // The device-history event is recorded once the project is authorized, also when the page then fails; the internal header is stripped.
        let events = GatewayHistory()
        let evRouter = Router(config: config, token: "tok", secrets: FakeSecrets(values: [:]), core: h, history: events)
        var missing = request("GET", "/minigw/v1/projects/1/kb/page/notes/999999", headers: headers)
        missing.device = Noise.Device(id: "dev-page", name: "page")
        let wm = FakeWriter(); await evRouter.handle(missing, writer: wm)
        #expect(wm.status == 404 && !wm.text.lowercased().contains("x-minigw-page-authorized"))
        #expect(events.history("dev-page").contains { $0.client == "kb page session, project 1" })
        let stranger = await adm(h, "POST", "/users", #"{"name":"page stranger"}"#)
        let user = try #require((json(stranger)["user"] as? [String: Any])?["id"] as? Int)
        #expect((await adm(h, "PUT", "/bindings/dev-stranger", "{\"user\":\(user)}")).status == 200)
        #expect((await adm(h, "POST", "/projects", #"{"slug":"reader","name":"Reader"}"#)).status == 200)
        #expect((await adm(h, "PUT", "/projects/2/members/\(user)", #"{"role":"reader"}"#)).status == 200)
        config.devices.append(DeviceConfig(id: "dev-stranger", name: "stranger"))
        let other = Router(config: config, token: "tok", secrets: FakeSecrets(values: [:]), core: h)
        for grantOnly in [false, true] {
            if grantOnly { #expect((await adm(h, "POST", "/grants", #"{"source":1,"reader":2,"class":"structure"}"#)).status == 200) }
            for path in paths where path.contains("/graph/") {
                var q = request("GET", path, headers: headers)
                q.device = Noise.Device(id: "dev-stranger", name: "stranger")
                let denied = FakeWriter(); await other.handle(q, writer: denied)
                #expect(denied.status == 403 && !denied.text.contains("repo:one") && !denied.text.contains("<svg"))
            }
        }
        #expect((await adm(h, "PATCH", "/projects/1", #"{"archived":true}"#)).status == 200)
        var archived = request("GET", paths[3], headers: headers)
        archived.device = Noise.Device(id: "dev-page", name: "page")
        let w = FakeWriter(); await router.handle(archived, writer: w)
        #expect(w.status == 403 && !w.text.contains("<svg"))
    }
    @Test(.blocking) func graphMachineAdmissionParity() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        #expect((await adm(h, "POST", "/projects", #"{"slug":"machine","name":"Machine"}"#)).status == 200)
        let issued = await adm(h, "POST", "/projects/1/machine-token")
        let credential = try #require(json(issued)["credential"] as? String)
        let saved = Router.agentPeer; Router.agentPeer = { _, _ in false }; defer { Router.agentPeer = saved }
        let router = Router(config: RouterConfig(), token: "tok", secrets: FakeSecrets(values: [:]), core: h)
        let paths = try JSONDecoder().decode([String].self, from: fixture("machine-scope.json"))
        for path in paths {
            var q = request("GET", path.replacingOccurrences(of: "{project}", with: "1"), headers: ["Authorization": "MinigwMachine " + credential])
            q.noiseHash = Data([1])
            let w = FakeWriter(); await router.handle(q, writer: w)
            #expect(w.status == 403, "\(path): \(w.text)")
            #expect(w.text.contains("no_project_access"))
        }
        for authorization in ["MinigwMachine", "Bearer tok,MinigwMachine " + credential, "MinigwMachine " + credential + ",MinigwMachine " + credential] {
            var q = request("GET", "/v1/models", headers: ["Authorization": authorization, "x-api-key": "tok"])
            q.noiseHash = Data([1])
            let w = FakeWriter(); await router.handle(q, writer: w)
            #expect(w.status == 403)
        }
        var plain = request("POST", "/minigw/v1/projects/1/graph/imports", headers: ["Authorization": "MinigwMachine " + credential, "x-minigw-encrypted": "true"], body: #"{"revision":"r1","size":1,"sha256":"0000000000000000000000000000000000000000000000000000000000000000"}"#)
        let w = FakeWriter(); await router.handle(plain, writer: w)
        #expect(w.status == 403)
        plain.noiseHash = Data([1])
        let admitted = FakeWriter(); await router.handle(plain, writer: admitted)
        #expect(admitted.status == 200, "\(admitted.text)")
        for headers in [["x-api-key": "tok"], ["cookie": "session=owner"],
                        ["authorization": "Bearer tok,MinigwMachine " + credential],
                        ["authorization": "MinigwMachine " + credential + ",MinigwMachine " + credential]] {
            var mixed = plain
            mixed.headers.merge(headers) { _, new in new }
            let w = FakeWriter(); await router.handle(mixed, writer: w)
            #expect(w.status == 403, "\(w.text)")
        }
        for permissive in [false, true] {
            var cfg = RouterConfig()
            cfg.allowPlainRemote = permissive; cfg.allowAnyDevice = permissive
            #expect(cfg.devices.isEmpty)
            let fallback = Router(config: cfg, token: "tok", secrets: FakeSecrets(values: [:]), core: h)
            var q = plain; q.peer = "127.0.0.1"; q.noiseHash = nil
            let w = FakeWriter(); await fallback.handle(q, writer: w)
            #expect(w.status == 403, "\(w.text)")
        }
        var foreign = plain; foreign.path = "/minigw/v1/projects/2/graph/imports"
        let scope = FakeWriter(); await router.handle(foreign, writer: scope)
        #expect(scope.status == 403)
        Router.agentPeer = { _, _ in true }
        plain.peer = "127.0.0.1"
        let agent = FakeWriter(); await router.handle(plain, writer: agent)
        #expect(agent.status == 403)
        Router.agentPeer = { _, _ in false }
        var runConfig = RouterConfig(); runConfig.claudeCLI.allowLocalTools = true; runConfig.claudeCLI.askOthers = true
        runConfig.scratchFolder = tempDir("machine-run").path
        let runRouter = Router(config: runConfig, token: "tok", secrets: FakeSecrets(values: [:]), core: h)
        let run = try #require(await runRouter.startAgentRun(request("POST", "/v1/messages"), kind: "claude", dir: nil))
        defer { run.stop() }
        let runDenied = FakeWriter()
        await AgentRun.$current.withValue(run) { await runRouter.handle(plain, writer: runDenied) }
        #expect(runDenied.status == 403)
        let id = String(credential.prefix(32))
        #expect((await adm(h, "DELETE", "/projects/1/machine-token/" + id)).status == 200)
        let revoked = FakeWriter(); await router.handle(plain, writer: revoked)
        #expect(revoked.status == 403)
        let audit = await h.call(context: .admin, request: CoreRequest(method: "GET", path: "/audit", query: "limit=500"))
        let events = try #require(json(audit)["events"] as? [[String: Any]])
        let machineEvents = events.filter { ($0["action"] as? String)?.hasPrefix("machine.") == true }
        #expect(!machineEvents.isEmpty)
        #expect(machineEvents.allSatisfy { ($0["actor"] as? String)?.hasPrefix("machine-token:") == true })
        for admitted in [false, true] {
            #expect(machineEvents.contains {
                $0["actor"] as? String == "machine-token:" + id &&
                ($0["detail"] as? [String: Any])?["admitted"] as? Bool == admitted
            })
        }
        #expect(!String(decoding: audit.body, as: UTF8.self).contains(credential))
        let down = Router(config: RouterConfig(), token: "tok", secrets: FakeSecrets(values: [:]))
        let missing = FakeWriter(); await down.handle(plain, writer: missing)
        #expect(missing.status == 503)
    }

    @Test(.blocking) func graphMachineFailureAuditParity() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        let cases: [(String, String, String, Bool, Bool, Int)] = [
            ("POST", "", "", true, false, 413),
            ("POST", "", "", false, true, 400),
            ("POST", "", "{", false, false, 400),
            ("POST", "", #"{"extra":1}"#, false, false, 400),
            ("PUT", "/unused/chunks/0", "{", false, false, 400),
            ("POST", "/unused/commit", "{}", false, false, 400),
            ("POST", "", #"{"revision":"r1","size":0,"sha256":"bad"}"#, false, false, 400)
        ]
        for (index, c) in cases.enumerated() {
            let project = index + 1
            #expect((await adm(h, "POST", "/projects", "{\"slug\":\"failure-\(index)\",\"name\":\"Failure\"}")).status == 200)
            let issued = await adm(h, "POST", "/projects/\(project)/machine-token")
            let credential = try #require(json(issued)["credential"] as? String)
            var cx = CoreContext(kind: .machine); cx.encrypted = true
            var q = CoreRequest(method: c.0, path: "/minigw/v1/projects/\(project)/graph/imports" + c.1,
                                body: Data(c.2.utf8), bodyTooLarge: c.3, bodyUnreadable: c.4)
            q.header["Authorization"] = ["MinigwMachine " + credential]
            let response = await h.call(context: cx, request: q)
            #expect(response.status == c.5)
            let audit = await h.call(context: .admin, request: CoreRequest(method: "GET", path: "/audit", query: "limit=500"))
            let events = try #require(json(audit)["events"] as? [[String: Any]])
            let failures = events.filter {
                $0["actor"] as? String == "machine-token:" + String(credential.prefix(32)) &&
                ($0["detail"] as? [String: Any])?["admitted"] as? Bool == false
            }
            #expect(failures.count == 1)
            let detail = try #require(failures.first?["detail"] as? [String: Any])
            #expect(detail["attempts"] as? Int == 1)
            #expect(detail["status"] as? Int == c.5)
        }
    }

    @Test(.blocking) func graphMachineStagingFailureAuditParity() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        for project in 1...5 {
            #expect((await adm(h, "POST", "/projects", "{\"slug\":\"staging-\(project)\",\"name\":\"Staging\"}")).status == 200)
        }
        let issued = await adm(h, "POST", "/projects/1/machine-token")
        let credential = try #require(json(issued)["credential"] as? String)
        var cx = CoreContext(kind: .machine); cx.encrypted = true
        func call(_ method: String, _ path: String, _ body: String = "") async -> CoreResponse {
            await h.call(context: cx, request: CoreRequest(method: method, path: "/minigw/v1/projects/1/graph/imports" + path,
                         header: ["Authorization": ["MinigwMachine " + credential]], body: Data(body.utf8)))
        }
        let beginBody = "{\"revision\":\"r1\",\"size\":1,\"sha256\":\""+String(repeating: "0", count: 64)+"\"}"
        let begun = await call("POST", "", beginBody)
        #expect(begun.status == 200)
        let upload = try #require(json(begun)["id"] as? String)
        #expect((await call("PUT", "/"+upload+"/chunks/0", #"{"data":"eA=="}"#)).status == 200)
        #expect((await call("PUT", "/"+upload+"/chunks/0", #"{"data":"eQ=="}"#)).status == 409)
        var committed = await call("POST", "/"+upload+"/commit")
        let deadline = Date().addingTimeInterval(10)
        while committed.status == 202 && Date() < deadline {
            try await Task.sleep(for: .milliseconds(5))
            committed = await call("POST", "/"+upload+"/commit")
        }
        #expect(committed.status == 400)
        for project in 2...5 {
            #expect((await adm(h, "POST", "/projects/\(project)/graph/imports", #"{"revision":"r1","size":1}"#)).status == 200)
        }
        #expect((await call("POST", "", beginBody)).status == 400)
        let audit = await h.call(context: .admin, request: CoreRequest(method: "GET", path: "/audit", query: "limit=500"))
        let events = try #require(json(audit)["events"] as? [[String: Any]])
        for (operation, status) in [("begin", 400), ("chunk", 409), ("commit", 400)] {
            let failures = events.filter {
                let detail = $0["detail"] as? [String: Any]
                return $0["actor"] as? String == "machine-token:" + String(credential.prefix(32)) &&
                    detail?["admitted"] as? Bool == false && detail?["operation"] as? String == operation
            }
            #expect(failures.count == 1)
            let detail = try #require(failures.first?["detail"] as? [String: Any])
            #expect(detail["attempts"] as? Int == 1)
            #expect(detail["status"] as? Int == status)
        }
    }

    @Test(.blocking) func graphMachineResetRecoveryParity() async throws {
        let store = tempDir("machine-reset").appendingPathComponent("core")
        let h = try await helper(store: store); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        #expect((await adm(h, "POST", "/projects", #"{"slug":"recover","name":"Recover"}"#)).status == 200)
        let issued = await adm(h, "POST", "/projects/1/machine-token")
        let credential = try #require(json(issued)["credential"] as? String)
        try Data("broken".utf8).write(to: store.appendingPathComponent("core.machine-revocations"))
        let blocked = await adm(h, "POST", "/projects/1/machine-token")
        #expect(blocked.status == 400)
        #expect(String(decoding: blocked.body, as: UTF8.self).contains("reset"))
        let reset = await adm(h, "POST", "/projects/1/machine-token/reset")
        #expect(reset.status == 200)
        #expect(String(decoding: reset.body, as: UTF8.self).contains("every project"))
        var cx = CoreContext(kind: .machine); cx.encrypted = true
        var q = CoreRequest(method: "POST", path: "/minigw/v1/projects/recover/graph/imports")
        q.header["Authorization"] = ["MinigwMachine " + credential]
        #expect((await h.call(context: cx, request: q)).status == 403)
        #expect((await adm(h, "POST", "/projects/1/machine-token")).status == 200)
    }

    @Test func graphMachineDuplicateHeaders() throws {
        let raw = Data("GET /v1/models HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: MinigwMachine id.secret\r\nAuthorization: Bearer tok\r\n\r\n".utf8)
        guard case .request(let q) = HTTPParser.parse(raw) else { Issue.record("parse failed"); return }
        #expect(CoreRoutes.isMachine(q))
        #expect(q.header("authorization") == "MinigwMachine id.secret,Bearer tok")
        var cx = CoreContext(kind: .machine); cx.encrypted = true
        #expect(cx.json["kind"] as? String == "machine")
        #expect(cx.json["encrypted"] as? Bool == true)
        let large = Data("POST /minigw/admin/v1/projects HTTP/1.1\r\nAuthorization: MinigwMachine id.secret\r\nContent-Length: 1048577\r\n\r\n".utf8)
        let small = Data("POST /minigw/v1/projects/machine/graph/imports HTTP/1.1\r\nAuthorization: MinigwMachine x\r\nContent-Length: 42\r\n\r\n".utf8)
        #expect(RouterServer.machinePreflight(small)?.body.isEmpty == true)
        #expect(RouterServer.machinePreflight(small, encrypted: true) == nil)
        #expect(RouterServer.machinePreflight(small, encrypted: true, agentPeer: true)?.body.isEmpty == true)
        let head = try #require(RouterServer.machinePreflight(large, encrypted: true))
        #expect(CoreRoutes.isMachine(head))
        #expect(head.body.isEmpty)
    }

    @Test func teamsKBNoteRetrievalParity() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        var cfg = RouterConfig()
        for (index, user) in ["ana", "bor", "eva", "fani"].enumerated() {
            let created = await adm(h, "POST", "/users", "{\"name\":\"\(user)\"}")
            let id = (json(created)["user"] as! [String: Any])["id"] as! Int
            #expect((await adm(h, "PUT", "/bindings/dev-\(user)", "{\"user\":\(id)}")).status == 200)
            cfg.devices.append(DeviceConfig(id: "dev-\(user)", name: user))
            if index == 0 { #expect((await adm(h, "POST", "/projects", #"{"slug":"fakture","name":"Fakture"}"#)).status == 200) }
            let role = user == "fani" ? "admin" : user == "eva" ? "reader" : "developer"
            #expect((await adm(h, "PUT", "/projects/1/members/\(id)", "{\"role\":\"\(role)\"}")).status == 200)
        }
        let saved = Router.agentPeer; Router.agentPeer = { _, _ in false }; defer { Router.agentPeer = saved }
        let router = Router(config: cfg, token: "tok", secrets: FakeSecrets(values: [:]), core: h)
        let data = try Data(contentsOf: clientDir.appendingPathComponent("testdata/teams-kb-retrieval.json"))
        let cases = try JSONSerialization.jsonObject(with: data) as! [[String: Any]]
        var note = 0
        var invisible: Data?
        for c in cases {
            let user = c["user"] as! String
            let path = "/minigw/v1/projects/1/notes" + (c["path"] as! String).replacingOccurrences(of: "{note}", with: String(note))
            var headers = ["Authorization": "Bearer tok"]
            if let key = c["key"] as? String { headers["Idempotency-Key"] = key }
            var q = request(c["method"] as! String, path, headers: headers, body: c["body"] as? String ?? "")
            q.device = Noise.Device(id: "dev-\(user)", name: user)
            let w = FakeWriter(); await router.handle(q, writer: w)
            #expect(w.status == c["want"] as? Int, "\(c)")
            // FakeWriter includes the HTTP head; parse only its JSON body.
            let body = w.text.components(separatedBy: "\r\n\r\n").last ?? ""
            if w.status == 201 { note = (try JSONSerialization.jsonObject(with: Data(body.utf8)) as! [String: Any])["id"] as! Int }
            if w.status == 404 {
                let bytes = Data(body.utf8)
                if invisible == nil { invisible = bytes }
                #expect(bytes == invisible)
            }
        }
    }

    @Test func pathTestsMirrorGoThroughTheSharedFixture() throws {
        let rows = try JSONSerialization.jsonObject(with: fixture("paths.json")) as! [[String: Any]]
        #expect(rows.count > 20)
        for r in rows {
            let (kind, method, path, want) = (r["kind"] as! String, r["method"] as! String, r["path"] as! String, r["want"] as! Bool)
            let got = kind == "member" ? CoreRoutes.isMemberPath(path) : CoreRoutes.isAdminPath(method, path)
            #expect(got == want, "\(kind) \(method) \(path)")
        }
    }

    @Test func fixedBodiesAreTheOnesCoreapiAsserts() throws {
        #expect(CoreResponse.unavailable.body == (try fixture("unavailable.json")) && CoreResponse.unavailable.status == 503)
        #expect(CoreResponse.noProjectAccess.body == (try fixture("no_project_access.json")) && CoreResponse.noProjectAccess.status == 403)
    }

    @Test func memberRequestRoundTripThroughTheRealHelper() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        // ensure-owner ran before project routes: the owner is the OS account name we gave
        let users = json(await adm(h, "GET", "/users"))["users"] as? [[String: Any]]
        #expect(users?.count == 1 && users?[0]["name"] as? String == "tester" && users?[0]["owner"] as? Bool == true)
        #expect((await adm(h, "PUT", "/bindings/dev-A", #"{"user":1}"#)).status == 200)
        #expect((await adm(h, "POST", "/projects", #"{"slug":"fakture","name":"Fakture"}"#)).status == 200)
        #expect((await adm(h, "PUT", "/projects/1/members/1", #"{"role":"developer"}"#)).status == 200)
        let ask = { (dev: String, approved: Bool) in
            await h.call(context: CoreContext(kind: .member, device: dev, approved: approved), request: CoreRequest(method: "GET", path: "/minigw/v1/projects"))
        }
        let ok = await ask("dev-A", true)
        #expect(ok.status == 200 && ok.value("Content-Type") == "application/json")
        let list = try JSONSerialization.jsonObject(with: ok.body) as? [[String: Any]]
        #expect(list?.count == 1 && list?[0]["slug"] as? String == "fakture" && list?[0]["role"] as? String == "developer")
        // #137: the refusal names the missing condition (the shared text is client/coreapi/testdata/access_errors.json);
        // a caller without a device keeps the fixed body.
        let texts = try JSONSerialization.jsonObject(with: fixture("access_errors.json")) as! [String: String]
        let notApproved = await ask("dev-A", false), unbound = await ask("dev-Z", true), noDevice = await ask("", true)
        let message = { (r: CoreResponse) in ((json(r)["error"] as? [String: Any])?["message"] as? String) ?? "" }
        #expect(notApproved.status == 403 && message(notApproved) == texts["device_not_listed"]!.replacingOccurrences(of: "{device}", with: "dev-A"))
        #expect(unbound.status == 403 && message(unbound) == texts["device_not_bound"]!.replacingOccurrences(of: "{device}", with: "dev-Z"))
        #expect(noDevice == CoreResponse.noProjectAccess)  // the helper's own bytes equal the fixture
        let nope = await h.call(context: CoreContext(kind: .member, device: "dev-A", approved: true), request: CoreRequest(method: "GET", path: "/minigw/v1/projects/nope"))
        #expect(nope.status == 404)
        let epoch = await h.epoch()
        #expect(epoch != nil)
    }

    @Test func routerForwardsMemberRoutesWithTheTunnelDeviceAndTheOrderOfGo() async throws {
        let saved = Router.agentPeer; Router.agentPeer = { _, _ in false }; defer { Router.agentPeer = saved }
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        _ = await adm(h, "PUT", "/bindings/dev-A", #"{"user":1}"#)
        _ = await adm(h, "POST", "/projects", #"{"slug":"fakture","name":"Fakture"}"#)
        _ = await adm(h, "PUT", "/projects/1/members/1", #"{"role":"developer"}"#)
        var cfg = RouterConfig()
        cfg.devices = [DeviceConfig(id: "dev-A", name: "A")]
        let router = Router(config: cfg, token: "tok", secrets: FakeSecrets(values: [:]), core: h)
        func ask(_ target: String = "/minigw/v1/projects", token: String? = "tok", device: String? = "dev-A", peer: String = "127.0.0.1", method: String = "GET",
                 body: String = "", extra: [String: String] = [:]) async -> FakeWriter {
            var q = request(method, target, headers: (token.map { ["Authorization": "Bearer " + $0] } ?? [:]).merging(extra) { $1 }, body: body)
            q.peer = peer
            q.device = device.map { Noise.Device(id: $0, name: "x") }
            let w = FakeWriter()
            await router.handle(q, writer: w)
            return w
        }
        let good = await ask()
        #expect(good.status == 200 && good.text.contains(#""slug":"fakture""#) && good.text.contains("request-id: req_"))
        // before the generic refusals, as in Go: no token is the fixed 403 (the models' 401), an unknown device on another
        // computer is the fixed 403 from the core (the models' device refusal text), and plain HTTP without a device has none
        let noToken = await ask(token: nil)
        #expect(noToken.status == 403 && noToken.text.hasSuffix(String(decoding: CoreResponse.noProjectAccess.body, as: UTF8.self)))
        let stranger = await ask(device: "dev-X", peer: "192.0.2.5")
        #expect(stranger.status == 403 && stranger.text.contains("no_project_access") && !stranger.text.contains("Settings"))
        let noDevice = await ask(device: nil, peer: "192.0.2.5")
        #expect(noDevice.text.contains("no_project_access"))
        // the loopback exception of the model routes does not apply: a device that is not on the approved list gets nothing
        let unlisted = await ask(device: "dev-B"), thisMac = await ask(device: nil)
        #expect(unlisted.text.contains("no_project_access") && thisMac.text.contains("no_project_access"))  // this Mac without a device: no exception
        // an agent of this gateway may not use the routes
        Router.agentPeer = { _, _ in true }
        let agent = await ask()
        #expect(agent.text.contains("no_project_access"))
        Router.agentPeer = { _, _ in false }
        // the path is the decoded one, the query and the Idempotency-Key travel, the body is bounded
        let encoded = await ask("/minigw/v1/projects/fak%74ure"), withQuery = await ask("/minigw/v1/projects?archived=1")
        #expect(encoded.text.contains(#""slug":"fakture""#) && withQuery.status == 200)
        let big = await ask("/minigw/v1/projects/1/notes", method: "POST", body: String(repeating: "x", count: CoreHelper.maxBody + 10), extra: ["Idempotency-Key": "k1"])
        #expect(big.status == 413 && big.text.contains("too_large"))
        // the generic checks still apply to the model routes
        let models = await ask("/v1/models", token: nil)
        #expect(models.status == 401)
    }

    @Test func adminRoutesOfTheCoreAreForwardedAfterAdminAuthentication() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        let app = FakeApp()
        func router() -> Router {
            Router(config: app.config, token: "tok", secrets: FakeSecrets(values: [:]),
                   admin: AdminHooks(secret: adminSecret, connect: "t", version: "9", installed: { false }, commit: { f, _ in var c = app.config; try f(&c); app.config = c; return c }, rotateToken: { "x" }), core: h)
        }
        let users = await admin(router(), "GET", "/users"), noAuth = await admin(router(), "GET", "/users", auth: nil)
        let remote = await admin(router(), "GET", "/users", peer: "192.168.1.9"), status = await admin(router(), "GET", "/status")
        #expect(users.status == 200 && users.text.contains(#""name":"tester""#) && users.text.contains("no-store"))
        #expect(noAuth.status == 401 && remote.status == 403)  // authentication first, unchanged
        #expect(status.status == 200)                           // not a core route: the gateway's own
        let down = Router(config: app.config, token: "tok", secrets: FakeSecrets(values: [:]),
                          admin: AdminHooks(secret: adminSecret, connect: "t", version: "9", installed: { false }, commit: { _, _ in app.config }, rotateToken: { "x" }), core: nil)
        let r = await admin(down, "GET", "/users")
        #expect(r.status == 503 && r.text.contains("not running"))
    }

    @Test func helperMissingIsA503AndNothingCrashes() async throws {
        let h = try await helper(URL(fileURLWithPath: "/nonexistent/minigw-core")); h.start(); defer { h.stop() }
        // keeps trying with a backoff (0.05, 0.1, 0.2 s here: the third spawn is due 0.15 s after start); wait for it, with a deadline
        var tries = 0
        while h.restarts < 2 && tries < 1000 { try await Task.sleep(for: .milliseconds(10)); tries += 1 }
        #expect(h.restarts >= 2, "restarts: \(h.restarts) after 10 s")
        #expect(h.isReady == false)
        #expect(h.pid == nil)
        let r = await h.call(context: .admin, request: CoreRequest(method: "GET", path: "/users"))
        #expect(r == .unavailable)
        let router = Router(config: RouterConfig(), token: "tok", secrets: FakeSecrets(values: [:]), core: h)
        var q = request("GET", "/minigw/v1/projects", headers: ["Authorization": "Bearer tok"]); q.device = Noise.Device(id: "d", name: "d")
        let w = FakeWriter(); await router.handle(q, writer: w)
        #expect(w.status == 503 && w.text.contains("core_unavailable"))
        let none = Router(config: RouterConfig(), token: "tok", secrets: FakeSecrets(values: [:]))  // no helper at all
        let w2 = FakeWriter(); await none.handle(q, writer: w2)
        #expect(w2.status == 503)
    }

    @Test func helperKilledMidRequestGives503ThenRecovers() async throws {
        let h = try await helper(); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        let first = try #require(h.pid)
        kill(first, SIGSTOP)  // frozen: the request below waits for an answer that does not come
        async let answer = h.call(context: .admin, request: CoreRequest(method: "GET", path: "/users"))
        try await Task.sleep(nanoseconds: 300_000_000)
        kill(first, SIGKILL)  // our own child dies mid-request
        let dead = await answer
        let recovered = await h.waitReady()
        #expect(dead == .unavailable && recovered)  // the supervisor started a new one
        #expect(h.pid != nil && h.pid != first && h.restarts >= 1)
        let again = await adm(h, "GET", "/users")
        #expect(again.status == 200 && String(decoding: again.body, as: UTF8.self).contains("tester"))  // same store: the owner is still there
    }

    @Test func versionMismatchRefusesForGoodWithoutARestartLoop() async throws {
        let h = try await helper(versions: 2...3); h.start(); defer { h.stop() }
        var tries = 0
        while h.fatalError == nil && tries < 1000 { try await Task.sleep(for: .milliseconds(10)); tries += 1 }
        guard case .versionMismatch(let why)? = h.fatalError else { Issue.record("fatal: \(String(describing: h.fatalError))"); return }
        #expect(why.contains("supports protocol 1..1") && h.restarts == 0 && h.isReady == false)  // one start, no loop
        let r = await h.call(context: .admin, request: CoreRequest(method: "GET", path: "/users"))
        #expect(r == .unavailable)
    }

    /// An upgrade that takes longer than the hello limit is waited for (the app used to kill the helper after 5 s and retry in a loop): the
    /// helper says it is upgrading, the app shows that where it shows "starting", and the same process comes up when the upgrade is done.
    @Test func aSlowUpgradeIsWaitedForNotKilled() async throws {
        let store = tempDir("store").appendingPathComponent("core")
        try CoreHelper.prepareStoreFolder(store)
        let bin = try await SlowHelperBuild.shared.binary()
        let h = CoreHelper(binary: bin, store: store, ownerName: "tester", marks: MemoryMarks(), versions: 1...1, backoff: [0.05], requestTimeout: 10,
                           helloTimeout: 0.5, upgradeTimeout: 120)
        h.start(); defer { h.stop() }
        var said = ""
        for _ in 0..<1500 where said.isEmpty { said = h.startingDetail; if said.isEmpty { try? await Task.sleep(nanoseconds: 20_000_000) } }
        #expect(said == "upgrading the database (schema 8 to 99)")
        try? await Task.sleep(nanoseconds: 1_500_000_000)  // three times the hello limit: it must still be waiting, not killed and restarted
        #expect(h.restarts == 0 && h.isStarting && !h.isReady)
        let line = await CoreStatus.line(for: h)
        #expect(line.hasPrefix("projects: starting (upgrading the database (schema 8 to 99)"), "\(line)")
        FileManager.default.createFile(atPath: store.appendingPathComponent(".release-upgrade").path, contents: Data())
        #expect(await h.waitReady(timeout: 30))
        #expect(h.restarts == 0 && h.startingDetail.isEmpty)
    }

    @Test func deviceRemovedWhileTheHelperIsDownIsReconciledAtTheNextStart() async throws {
        let store = tempDir("store").appendingPathComponent("core"), marks = MemoryMarks()
        let a = try await helper(store: store, marks: marks); a.start()
        #expect(await a.waitReady())
        let before = try #require(await a.epoch())
        a.stop()
        // the helper is down: the removal is durable (the mark) and says so
        let down = try await helper(URL(fileURLWithPath: "/nonexistent/minigw-core"), store: store, marks: marks); down.start()
        let deferred = await down.revoke("dev-gone"), pending = await marks.list()
        #expect(deferred == .deferred && pending == ["dev-gone"])
        down.stop()
        // the next start sends reconcile before project routes are served
        let c = try await helper(store: store, marks: marks); c.start(); defer { c.stop() }
        #expect(await c.waitReady())
        let left = await marks.list(), epoch1 = await c.epoch()
        #expect(left.isEmpty && epoch1 == before + 1)
        // with the helper up, a removal raises the epoch before revoke returns
        let done = await c.revoke("dev-gone-2"), epoch2 = await c.epoch(), left2 = await marks.list()
        #expect(done == .done && epoch2 == before + 2 && left2.isEmpty)
    }

    @Test func adminDeleteDeviceRevokesBeforeItAnswersAndKeepsTheMarkWhenTheHelperIsDown() async throws {
        let saved = Router.agentPeer; Router.agentPeer = { _, _ in false }; defer { Router.agentPeer = saved }
        let marks = MemoryMarks()
        let h = try await helper(marks: marks); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        let id = String(repeating: "A", count: 43)
        var c = RouterConfig(); c.devices = [DeviceConfig(id: id, name: "Air")]
        let app = FakeApp(c)
        func router(_ core: CoreHelper) -> Router {
            Router(config: app.config, token: "tok", secrets: FakeSecrets(values: [:]),
                   admin: AdminHooks(secret: adminSecret, connect: "t", version: "9", installed: { false },
                                     commit: { f, _ in var n = app.config; try f(&n); app.config = RouterConfig.markingRemovals(n, old: app.config).config; return n }, rotateToken: { "x" }),
                   core: core)
        }
        let e0 = try #require(await h.epoch())
        let r = await admin(router(h), "DELETE", "/devices/" + id)
        #expect(r.status == 200)
        let e1 = await h.epoch(), m1 = await marks.list()
        #expect(e1 == e0 + 1 && m1.isEmpty)  // raised before the answer
        #expect(app.config.devices.isEmpty && app.config.pendingRevocations.isEmpty == false)  // the save carried the mark; the helper cleared it in its own marks
        // helper down: still 200, the mark stays
        let id2 = String(repeating: "B", count: 43)
        app.config.devices = [DeviceConfig(id: id2, name: "PC")]
        let down = try await helper(URL(fileURLWithPath: "/nonexistent/minigw-core"), marks: marks); down.start(); defer { down.stop() }
        let r2 = await admin(router(down), "DELETE", "/devices/" + id2)
        let m2 = await marks.list()
        #expect(r2.status == 200 && m2 == [id2])
    }

    @Test func removalsGetADurableMarkInTheSameSaveAsTheRemoval() {
        var old = RouterConfig(); old.devices = [DeviceConfig(id: "A", name: "a"), DeviceConfig(id: "B", name: "b")]; old.pendingRevocations = ["Z"]
        var new = old; new.devices = [DeviceConfig(id: "B", name: "b")]; new.pendingRevocations = []  // a stale copy's marks are not trusted
        let r = RouterConfig.markingRemovals(new, old: old)
        #expect(r.removed == ["A"] && r.config.pendingRevocations == ["Z", "A"] && r.config.devices.map(\.id) == ["B"])
        let again = RouterConfig.markingRemovals(r.config, old: r.config)
        #expect(again.removed.isEmpty && again.config.pendingRevocations == ["Z", "A"])
        let back = try? JSONDecoder().decode(RouterConfig.self, from: JSONEncoder().encode(r.config))
        #expect(back?.pendingRevocations == ["Z", "A"])
    }

    @Test func tableOfRequestsGivesByteIdenticalBodiesThroughSwiftAndTheHelper() async throws {
        let out = tempDir("parity")
        _ = try await run(["go", "test", "-count=1", "./coreapi", "-run", "TestParityTableIsServedInProcess"], in: clientDir, env: ["MG_PARITY_OUT": out.path])
        let rows = try JSONSerialization.jsonObject(with: Data(contentsOf: out.appendingPathComponent("cases.json"))) as! [[String: Any]]
        let h = try await helper(store: out.appendingPathComponent("store")); h.start(); defer { h.stop() }
        #expect(await h.waitReady())
        var checked = 0, runRows = 0
        var seen = Set<Int>()
        for row in rows {
            let cx = row["context"] as! [String: Any]
            let kind = cx["kind"] as! String
            let cap = (cx["run"] as? [String: Any]).map {  // the run port's context: the capability the Go table carries
                CoreRunCap(runId: $0["runId"] as! String, userId: $0["userId"] as! Int, deviceId: $0["deviceId"] as! String, projectId: $0["projectId"] as! Int, epoch: $0["epoch"] as! Int)
            }
            let context = CoreContext(kind: CoreContext.Kind(rawValue: kind)!, device: cx["device"] as? String ?? "", approved: cx["approved"] as? Bool ?? false,
                                      agentPeer: cx["agentPeer"] as? Bool ?? false, run: cap)
            let request = try #require(CoreRequest(json: row["request"] as! [String: Any]))
            let want = try #require(CoreResponse(json: row["response"] as! [String: Any]))
            let got = await h.call(context: context, request: request)
            #expect(got.status == want.status && got.header == want.header && got.body == want.body, "\(row["name"] as! String)")
            seen.insert(want.status); checked += 1
            if kind == "run" { runRows += 1; #expect(cap != nil) }
        }
        #expect(checked == 58 && runRows == 8 && rows.count == checked)  // every row of the table (incl. the KB submission routes), the 8 run rows included
        #expect(seen.isSuperset(of: [200, 400, 403, 404, 413]))  // incl. a no-device 403 and a 404
        #expect(rows.contains { ($0["name"] as! String) == "member: no device" })
    }
}
