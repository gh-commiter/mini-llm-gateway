import Foundation
import Testing
@testable import RouterCore

/// #195: minigw-guard (MGGuard) around an agent run, with MGCrashTool standing in for a program the agent starts that crashes.
/// Both come from `swift build` (next to the test bundle, or .build/debug of this package).
@Suite(.blocking) struct CrashGuardTests {
    static let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

    static func built(_ name: String) throws -> String {
        let candidates = [TestNet.testImageDirectory().map { $0 + "/" + name }, root.appendingPathComponent(".build/debug/" + name).path].compactMap { $0 }
        return try #require(candidates.first { FileManager.default.isExecutableFile(atPath: $0) }, "\(name) is not built: run swift build first")
    }

    /// Crash reports of the test tool (none expected): the files in DiagnosticReports named after it; an absent folder is none.
    static func reports() -> Set<String> {
        let dir = NSHomeDirectory() + "/Library/Logs/DiagnosticReports"
        return Set(((try? FileManager.default.contentsOfDirectory(atPath: dir)) ?? []).filter { $0.hasPrefix("MGCrashTool") })
    }

    /// A run folder (removed by the caller) and a guard writing its report there.
    static func setup() throws -> (dir: URL, crash: CrashGuard) {
        let dir = try #require(Sync.real(FileManager.default.temporaryDirectory)).appendingPathComponent("cg-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return (dir, CrashGuard(dir: dir, helper: try built("MGGuard")))
    }

    /// The guard as the gateway starts it, directly: output, exit status and termination reason.
    static func guarded(_ crash: CrashGuard, _ exe: String, _ args: [String], input: String = "") throws -> (out: String, err: String, status: Int32, signaled: Bool) {
        let cmd = crash.wrap(exe, args)
        let p = Process(), i = Pipe(), o = Pipe(), e = Pipe()
        p.executableURL = URL(fileURLWithPath: cmd.exe)
        p.arguments = cmd.args
        p.standardInput = i; p.standardOutput = o; p.standardError = e
        try p.run()
        i.fileHandleForWriting.write(Data(input.utf8))
        try i.fileHandleForWriting.close()
        let errData = Pipe.readAsync(e)
        let out = String(decoding: o.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
        p.waitUntilExit()
        return (out, errData(), p.terminationStatus, p.terminationReason == .uncaughtSignal)
    }

    /// (i) no crash: nothing recorded, the run's answer as without the guard.
    @Test func noCrashNothingRecorded() async throws {
        let (dir, crash) = try Self.setup()
        defer { try? FileManager.default.removeItem(at: dir) }
        let tool = try Self.built("MGCrashTool"), out = dir.appendingPathComponent("out")
        let (text, _) = try await Codex.run("/bin/sh", args: ["-c", "'\(tool)' --ok && echo done > '\(out.path)'"], cwd: dir, prompt: "", output: out, crash: crash)
        #expect(text == "done")
        #expect(crash.read().crashes.isEmpty)
        let found = crash.finish(rid: "t", agent: "codex")
        #expect(found.note == nil && found.breaker == nil)
    }

    /// (ii) one grandchild crashes: one record (name, signal), the run goes on and succeeds, and no crash report is written.
    @Test func grandchildCrashIsRecordedAndKeptOffTheDesktop() async throws {
        let (dir, crash) = try Self.setup()
        defer { try? FileManager.default.removeItem(at: dir) }
        let before = Self.reports()
        let tool = try Self.built("MGCrashTool"), out = dir.appendingPathComponent("out")
        let (text, _) = try await Codex.run("/bin/sh", args: ["-c", "'\(tool)' --spawn 1 --abort; echo done > '\(out.path)'"], cwd: dir, prompt: "", output: out, crash: crash)
        #expect(text == "done")
        let crashes = crash.read().crashes
        #expect(crashes.count == 1 && crashes.first?.name == "MGCrashTool" && crashes.first?.signal == Int(SIGABRT) && (crashes.first?.pid ?? 0) > 0)
        let found = crash.finish(rid: "t", agent: "codex")
        #expect(found.note == "a program started by the agent crashed: MGCrashTool (signal 6); crash reports of agent runs are kept off this Mac's desktop")
        #expect(found.breaker == nil)
        #expect(!FileManager.default.fileExists(atPath: crash.report.path))
        try await Task.sleep(for: .seconds(3))  // the crash reporter writes a little after the crash
        #expect(Self.reports() == before)
    }

    /// (ii) through the system sandbox wrapper (sandbox-exec, as Claude CLI, Copilot and minigw run start): the port still reaches the grandchild.
    @Test(.blocking) func crashUnderSandboxExecIsRecorded() throws {
        let (dir, crash) = try Self.setup()
        defer { try? FileManager.default.removeItem(at: dir) }
        let r = try Self.guarded(crash, "/usr/bin/sandbox-exec", ["-p", "(version 1)(allow default)", try Self.built("MGCrashTool"), "--spawn", "1", "--segv"])
        #expect(r.status == 0 && !r.signaled)
        #expect(crash.read().crashes.map(\.signal) == [Int(SIGSEGV)])
    }

    /// (iii) a storm: the breaker ends the run (its whole tree), the error is the breaker's, nothing is left and no crash report is written.
    @Test func stormTripsTheBreaker() async throws {
        let (dir, crash) = try Self.setup()
        defer { try? FileManager.default.removeItem(at: dir) }
        let before = Self.reports()
        let tool = try Self.built("MGCrashTool"), out = dir.appendingPathComponent("out")
        let pid = PidBox()
        await #expect(throws: Codex.Failure.self) {
            _ = try await Codex.run("/bin/sh", args: ["-c", "'\(tool)' --spawn 30 --abort; echo done > '\(out.path)'"], cwd: dir, prompt: "", output: out,
                                    crash: crash, started: { pid.set($0) })
        }
        let found = crash.finish(rid: "t", agent: "codex")
        #expect(found.breaker == "the gateway ended the run: a program the agent keeps starting crashed 10 times within 60 seconds (MGCrashTool (signal 6)). "
                + "On the Mac gateway GUI programs and browsers, also headless Chromium, cannot start inside the agent's sandbox: run such tests from your own session")
        #expect(found.note?.hasPrefix("programs started by the agent crashed 10 times, first MGCrashTool (signal 6)") == true)
        #expect(pid.get() > 0 && Darwin.kill(-pid.get(), 0) != 0, "the run's process group is gone")
        try await Task.sleep(for: .seconds(3))
        #expect(Self.reports() == before)
    }

    /// (iv) stdin, stdout, stderr, a non-zero exit and a death by signal pass through the guard unchanged; a crash signal of the direct child becomes 128 + signal.
    @Test(.blocking) func streamsAndStatusPassThrough() throws {
        let (dir, first) = try Self.setup()
        defer { try? FileManager.default.removeItem(at: dir) }
        let tool = try Self.built("MGCrashTool"), helper = try Self.built("MGGuard")
        let echo = try Self.guarded(first, tool, ["--echo"], input: "hello\n")
        #expect(echo.out == "hello\n" && echo.err == "stderr line\n" && echo.status == 0)
        let seven = try Self.guarded(CrashGuard(dir: dir, helper: helper), tool, ["--exit", "7"])
        #expect(seven.status == 7 && !seven.signaled)
        let term = try Self.guarded(CrashGuard(dir: dir, helper: helper), tool, ["--term"])
        #expect(term.status == SIGTERM && term.signaled)
        let crash = CrashGuard(dir: dir, helper: helper), abort = try Self.guarded(crash, tool, ["--abort"])
        #expect(abort.status == 128 + SIGABRT && !abort.signaled)
        #expect(crash.read().crashes.count == 1)  // the direct child's own crash is recorded too (one report file per run: the guard opens it O_EXCL)
        // a hardened system program starts directly under the guard (EXCEPTION_DEFAULT got the guard killed by the kernel here)
        let echoHi = try Self.guarded(CrashGuard(dir: dir, helper: helper), "/bin/echo", ["hi"])
        #expect(echoHi.out == "hi\n" && echoHi.status == 0 && !echoHi.signaled)
    }

    /// (v) a cancel still ends the whole tree (the guard ignores the group's SIGTERM and exits after its child).
    @Test func cancelKillsTheTree() async throws {
        let (dir, crash) = try Self.setup()
        defer { try? FileManager.default.removeItem(at: dir) }
        let tool = try Self.built("MGCrashTool"), started = dir.appendingPathComponent("started")
        let pid = PidBox()
        let task = Task {
            try await Codex.run("/bin/sh", args: ["-c", "touch '\(started.path)'; '\(tool)' --spawn 1 --hang"], cwd: dir, prompt: "", output: dir.appendingPathComponent("out"),
                                crash: crash, started: { pid.set($0) })
        }
        for _ in 0..<400 where !FileManager.default.fileExists(atPath: started.path) { try await Task.sleep(for: .milliseconds(50)) }
        try await Task.sleep(for: .milliseconds(300))  // the hanging grandchild is started 100 ms after the tool
        task.cancel()
        await #expect(throws: Codex.Failure.self) { _ = try await task.value }
        #expect(pid.get() > 0 && Darwin.kill(-pid.get(), 0) != 0, "the run's process group is gone")
        #expect(crash.read().crashes.isEmpty)
    }
}

extension CrashGuardTests {
    /// (iii, F1) a Claude CLI run that the breaker ends: the non-streamed reply is the breaker's error with x-should-retry: false (a retry would start the same storm).
    @Test func claudeBreakerReplyIsFinal() async throws {
        let base = try #require(Sync.real(FileManager.default.temporaryDirectory)).appendingPathComponent("cgc-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: base) }
        let tool = try Self.built("MGCrashTool"), exe = base.appendingPathComponent("claude")
        try Data("""
            #!/bin/sh
            [ "$1" = --version ] && { echo '2.1.0 (Claude Code)'; exit 0; }
            cat > /dev/null
            '\(tool)' --spawn 30 --abort
            echo '{"type":"result","subtype":"success","usage":{"output_tokens":1}}'

            """.utf8).write(to: exe)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: exe.path)
        var c = RouterConfig()
        c.scratchFolder = base.appendingPathComponent("scratch").path
        c.claudeCLI.enabled = true; c.claudeCLI.allowLocalTools = true; c.claudeCLI.executable = exe.path
        let router = Router(config: c, token: "tok", secrets: FakeSecrets(values: [:]))
        let w = FakeWriter(), before = Self.reports()
        try await CrashGuard.$testHelper.withValue(try Self.built("MGGuard")) {
            await router.handle(request("POST", "/v1/messages", headers: ["Authorization": "Bearer tok"],
                                        body: #"{"model":"claude-cli-haiku","messages":[{"role":"user","content":"go"}]}"#), writer: w)
        }
        #expect(w.status != 200 && w.text.contains("x-should-retry: false") && w.text.contains("the gateway ended the run"), "\(w.status) \(w.text.prefix(600))")
        try await Task.sleep(for: .seconds(3))
        #expect(Self.reports() == before)
    }

    /// (1) forged crash messages from inside the run: not recorded, no breaker, and a real crash afterwards is still recorded.
    @Test(.blocking) func forgedMessagesAreIgnored() throws {
        let (dir, crash) = try Self.setup()
        defer { try? FileManager.default.removeItem(at: dir) }
        let tool = try Self.built("MGCrashTool")
        let r = try Self.guarded(crash, "/bin/sh", ["-c", "'\(tool)' --forge 30 && '\(tool)' --spawn 1 --segv"])
        #expect(r.status == 0 && !r.signaled, "forging failed or the run was ended: \(r)")
        let found = crash.read()
        #expect(found.crashes.map(\.signal) == [Int(SIGSEGV)] && found.breaker == nil)
        #expect(found.crashes.first?.exception == 10 && found.crashes.first?.path.hasSuffix("/MGCrashTool") == true)  // EXC_CRASH, the program's path
    }

    /// (3) a name cut inside a multi-byte character (31 ASCII bytes + "é") does not hide the record: the guard writes printable ASCII only.
    @Test(.blocking) func oddNameIsKept() throws {
        let (dir, crash) = try Self.setup()
        defer { try? FileManager.default.removeItem(at: dir) }
        let odd = dir.appendingPathComponent("MGCrashTool-" + String(repeating: "x", count: 19) + "é")
        try FileManager.default.copyItem(atPath: try Self.built("MGCrashTool"), toPath: odd.path)
        let r = try Self.guarded(crash, odd.path, ["--spawn", "1", "--abort"])
        #expect(r.status == 0)
        let crashes = crash.read().crashes
        #expect(crashes.count == 1 && crashes.first?.name.hasPrefix("MGCrashTool-xxx") == true, "\(crashes)")
        #expect(crashes.allSatisfy { ($0.name + $0.path).unicodeScalars.allSatisfy { $0.value >= 0x20 && $0.value < 0x7f } })
    }
}

/// A pid set from the run's `started` callback.
private final class PidBox: @unchecked Sendable {
    private let lock = NSLock()
    private var pid: pid_t = 0
    func set(_ p: pid_t) { lock.lock(); pid = p; lock.unlock() }
    func get() -> pid_t { lock.lock(); defer { lock.unlock() }; return pid }
}

private extension Pipe {
    /// Reads the pipe to its end on a thread of its own; the closure waits for it.
    static func readAsync(_ p: Pipe) -> () -> String {
        let done = DispatchSemaphore(value: 0), box = DataBox()
        Thread { box.data = p.fileHandleForReading.readDataToEndOfFile(); done.signal() }.start()
        return { done.wait(); return String(decoding: box.data, as: UTF8.self) }
    }
}

private final class DataBox: @unchecked Sendable { var data = Data() }
