import Foundation
import Testing
@testable import RouterCore

struct ReasoningTests {
    static func cases() throws -> [[String: Any]] {
        let url = ClaudeCodeCases.root.appendingPathComponent("client/testdata/provider-reasoning.json")
        return try #require(JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [[String: Any]])
    }

    @Test func sharedBodyMapping() throws {
        for c in try Self.cases() {
            var body = c["input"] as! [String: Any]
            let applied = ProviderBody.applyReasoning(path: c["path"] as! String, header: c["header"] as? String, &body)
            #expect(applied == (c["applied"] as! Bool))
            #expect(NSDictionary(dictionary: body).isEqual(to: c["expected"] as! [String: Any]), "\(c["name"] ?? "")")
            ProviderBody.applyReasoning(path: c["path"] as! String, header: c["header"] as? String, &body)
            #expect(NSDictionary(dictionary: body).isEqual(to: c["expected"] as! [String: Any]))
        }
    }

    @Test(.blocking) func loopbackPassthrough() async throws {
        let provider = ProjectFakeGateway { _ in .init(status: 200, body: #"{"content":[],"usage":{"input_tokens":1,"output_tokens":1}}"#) }
        defer { provider.stop() }
        let router = Router(config: RouterConfig(), token: "tok", secrets: FakeSecrets(values: [:]), session: Router.defaultSession)
        let route = Route(provider: ProviderConfig(id: "reasoning", name: "Reasoning", enabled: true, baseURL: provider.url, aliases: "", insecure: true),
                          name: "provider-model", alias: "claude-provider-model", upstream: "provider-model", window: nil)
        for c in try Self.cases() {
            let input = try JSONSerialization.data(withJSONObject: c["input"]!)
            let req = request("POST", c["path"] as! String, headers: ["x-claude-mini-reasoning": c["header"] as! String], body: String(decoding: input, as: UTF8.self))
            let state = RequestState()
            state.admit(UsageEvent(id: "test", start: Date(), model: "test"))
            let status = await Router.$reqState.withValue(state) {
                await router.passthrough(req, body: c["input"] as! [String: Any], route: route, key: "test", rid: "test", writer: FakeWriter())
            }
            #expect(status == 200)
            let sent = try #require(provider.requests.last)
            #expect(sent.headers["x-claude-mini-reasoning"] == nil)
            var expected = c["expected"] as! [String: Any]
            expected["model"] = "provider-model"
            let actual = try #require(JSONSerialization.jsonObject(with: sent.body) as? [String: Any])
            #expect(NSDictionary(dictionary: actual).isEqual(to: expected))
            let value = c["applied"] as! Bool ? "off" : ""
            #expect(state.reasoning == value)
            #expect(state.event?.reasoning == value)
            #expect(state.event?.json["reasoning"] as? String == (value.isEmpty ? nil : value))
        }
    }

    @Test func oldSessionsAndAppliedRecord() throws {
        let raw = Data(#"{"id":"old","start":0,"last":0,"models":[]}"#.utf8)
        let old = try JSONDecoder().decode(GatewayHistory.Session.self, from: raw)
        #expect(old.reasoning == nil)
        #expect(GatewayHistory.json(old)["reasoning"] == nil)
        let history = GatewayHistory()
        var use = GatewayHistory.Use()
        use.session = "s"; use.model = "provider"; use.reasoning = "off"
        history.record(use)
        let current = try #require(history.sessions().first)
        #expect(GatewayHistory.json(current)["reasoning"] as? String == "off")
        let encoded = try JSONEncoder().encode(current)
        #expect(try JSONDecoder().decode(GatewayHistory.Session.self, from: encoded).reasoning == "off")
        use.reasoning = ""
        history.record(use)
        #expect(history.sessions().first?.reasoning == nil)
    }
    @Test func clientOptionsAndOutputCap() {
        for (env, args, value, ok) in [
            ("", ["-p"], "", true),
            ("off", ["-p"], "off", true),
            ("default", ["-p"], "default", true),
            ("bad", ["-p", "--minigw-reasoning", "off"], "off", true),
            ("off", ["-p", "--minigw-reasoning=default"], "default", true),
            ("default", ["-p", "--minigw-reasoning=default", "--minigw-reasoning", "off"], "off", true),
            ("off", ["-p", "--minigw-reasoning=off", "--minigw-reasoning", "default"], "default", true),
            ("high", ["-p"], "high", false),
            ("off\r\nx-bad: 1", ["-p"], "off\r\nx-bad: 1", false),
            ("off\n", ["-p"], "off\n", false),
            ("", ["-p", "--minigw-reasoning"], "", false),
            ("", ["-p", "--minigw-reasoning="], "", false),
            ("", ["-p", "--minigw-reasoning", "OFF"], "OFF", false),
        ] {
            let got = Profiles.takeReasoning(args, env: env)
            #expect(got.value == value && got.ok == ok && got.rest == ["-p"])
        }
        for value in ["1", "8192", "0001", "0", "-1", "+1", "1.5", "", "1\n", "1\r\nX=1", " 1", "999999999999999999999999"] {
            let allowed = ["1", "8192", "0001"].contains(value)
            #expect(Profiles.parentClaudeVar("CLAUDE_CODE_MAX_OUTPUT_TOKENS", value: value) == !allowed)
        }
        #expect(!Profiles.parentClaudeVar("claude_code_max_output_tokens", value: "42"))
        #expect(Profiles.parentClaudeVar("CLAUDE_CODE_EXTRA_BODY", value: "{}"))
        #expect(Profiles.parentClaudeVar("CLAUDE_CODE_OAUTH_TOKEN", value: "secret"))
    }

    @Test func takeReasoningStopsAtDoubleDash() {
        let a = Profiles.takeReasoning(["-p", "--minigw-reasoning", "off", "--", "--minigw-reasoning=off", "--minigw-reasoning"], env: nil)
        #expect(a.value == "off" && a.ok && a.rest == ["-p", "--", "--minigw-reasoning=off", "--minigw-reasoning"])
        let b = Profiles.takeReasoning(["-p", "--model", "M", "--", "--minigw-reasoning=off"], env: nil)
        #expect(b.value == "" && b.ok && b.rest == ["-p", "--model", "M", "--", "--minigw-reasoning=off"])
    }

    @Test(.blocking) func providerBodyBytes() async throws {
        let url = ClaudeCodeCases.root.appendingPathComponent("client/testdata/provider-reasoning-bytes.json")
        let cases = try #require(JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [[String: Any]])
        let provider = ProjectFakeGateway { _ in .init(status: 200, body: #"{"content":[],"usage":{"input_tokens":1,"output_tokens":1}}"#) }
        defer { provider.stop() }
        let router = Router(config: RouterConfig(), token: "tok", secrets: FakeSecrets(values: [:]), session: Router.defaultSession)
        let route = Route(provider: ProviderConfig(id: "reasoning", name: "Reasoning", enabled: true, baseURL: provider.url, aliases: "", insecure: true),
                          name: "provider-model", alias: "claude-provider-model", upstream: "provider-model", window: nil)
        var sent: [String: Data] = [:]
        for c in cases {
            let raw = c["body"] as! String
            var headers: [String: String] = [:]
            if let h = c["header"] as? String { headers["x-claude-mini-reasoning"] = h }
            let req = request("POST", "/v1/messages", headers: headers, body: raw)
            let state = RequestState()
            state.admit(UsageEvent(id: "test", start: Date(), model: "test"))
            let parsed = try #require(JSONSerialization.jsonObject(with: Data(raw.utf8)) as? [String: Any])
            let status = await Router.$reqState.withValue(state) {
                await router.passthrough(req, body: parsed, route: route, key: "test", rid: "test", writer: FakeWriter())
            }
            #expect(status == 200)
            let out = try #require(provider.requests.last).body
            let text = String(decoding: out, as: UTF8.self)
            let name = c["name"] as! String
            sent[name] = out
            for want in c["contains"] as! [String] { #expect(text.contains(want), "\(name): missing \(want) in \(text)") }
            for bad in c["absent"] as! [String] { #expect(!text.contains(bad), "\(name): unexpected \(bad) in \(text)") }
        }
        // JSONSerialization's key order is not fixed, so the two bodies are compared parsed (the text checks above cover the exact integers and Unicode)
        let a = try JSONSerialization.jsonObject(with: try #require(sent["absent header keeps everything"])) as? NSDictionary
        let d = try JSONSerialization.jsonObject(with: try #require(sent["default keeps everything"])) as? NSDictionary
        #expect(a != nil && a == d)
    }

    @Test(.blocking) func nestedClientHeader() throws {
        let provider = ProjectFakeGateway { _ in .init(status: 200, body: "data: {}\n\n") }
        defer { provider.stop() }
        let exe = ClaudeCodeCases.root.appendingPathComponent(".build/debug/MiniGW")
        try #require(FileManager.default.isExecutableFile(atPath: exe.path), "swift build first")
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("reasoning-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let auth = dir.appendingPathComponent("auth")
        try Data("rt".utf8).write(to: auth)
        for (env, flag, expected) in [("default", "off", "off"), ("off", "default", "default"), ("off", "", "off")] {
            let process = Process(), output = Pipe()
            process.executableURL = exe
            process.arguments = ["-p", "--model", "provider", "question"] + (flag.isEmpty ? [] : ["--minigw-reasoning=" + flag])
            process.environment = ["HOME": dir.path, "MINIGW_AGENT_URL": provider.url, "MINIGW_AGENT_AUTH_FILE": auth.path, "MINIGW_REASONING": env]
            process.standardOutput = output; process.standardError = output
            try process.run()
            let text = String(decoding: output.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
            process.waitUntilExit()
            #expect(process.terminationStatus == 0, "\(text)")
            #expect(provider.requests.last?.headers["x-claude-mini-reasoning"] == expected)
        }
    }

}
