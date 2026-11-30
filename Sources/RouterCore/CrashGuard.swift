import Foundation
import os

/// #195: every agent run and `minigw run` on the Mac gateway starts under minigw-guard (Sources/MGGuard, Contents/Helpers). Crashes of
/// anything in the run's process tree go to the guard, not to the system crash reporter: no crash reports on the gateway owner's
/// desktop with MiniGateway as the responsible process. The guard writes one line per crash into `report`; after its breaker limit
/// it ends the run's tree the way a cancel does. The gateway reads the file when the run has ended.
final class CrashGuard: @unchecked Sendable {
    static let log = Logger(subsystem: "dev.trojar.minigateway", category: "crashguard")

    /// Contents/Helpers/minigw-guard of the running app (build.sh puts it there); nil outside a bundle (swift run, tests): runs are not guarded.
    static let bundled: String? = {
        let p = Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/minigw-guard").path
        return FileManager.default.isExecutableFile(atPath: p) ? p : nil
    }()

    struct Crash: Equatable { let time: Date; let pid: Int32; let signal: Int; let name: String }

    let helper: String?, report: URL

    /// `dir`: a gateway folder the agents cannot write (Scratch/tmp).
    init(dir: URL, helper: String? = CrashGuard.bundled) {
        self.helper = helper
        report = dir.appendingPathComponent("crashes-\(UUID().uuidString)")
    }

    /// The command as the gateway starts it: under the guard, or unchanged without one.
    func wrap(_ exe: String, _ args: [String]) -> (exe: String, args: [String]) {
        guard let helper else { return (exe, args) }
        return (helper, [report.path, exe] + args)
    }

    /// What the guard recorded: the crashes, and the breaker's limit when it ended the run ("breaker <time> <crashes> <seconds>").
    func read() -> (crashes: [Crash], breaker: (crashes: Int, seconds: Int)?) {
        let text = (try? String(contentsOf: report, encoding: .utf8)) ?? ""
        var crashes: [Crash] = [], breaker: (Int, Int)?
        for line in text.split(separator: "\n") {
            let f = line.split(separator: " ", maxSplits: 4).map(String.init)
            if f.first == "crash", f.count == 5, let t = Double(f[1]), let pid = Int32(f[2]), let sig = Int(f[3]) {
                crashes.append(Crash(time: Date(timeIntervalSince1970: t), pid: pid, signal: sig, name: f[4]))
            } else if f.first == "breaker", f.count >= 4, let n = Int(f[2]), let s = Int(f[3]) {
                breaker = (n, s)
            }
        }
        return (crashes, breaker)
    }

    /// After the run: one log line per crash (name, pid, signal, time: no arguments or environment), the line for the caller (nil without crashes)
    /// and the breaker's error (nil when it did not end the run). The report file is removed.
    func finish(rid: String, agent: String) -> (note: String?, breaker: String?) {
        let (crashes, breaker) = read()
        try? FileManager.default.removeItem(at: report)
        for c in crashes {
            Self.log.error("\(rid, privacy: .public) \(agent, privacy: .public): a program it started crashed: \(c.name, privacy: .public) pid=\(c.pid) signal=\(c.signal) at=\(c.time.ISO8601Format(), privacy: .public)")
        }
        guard let first = crashes.first else { return (nil, nil) }
        let what = "\(first.name) (signal \(first.signal))"
        let note = (crashes.count == 1 ? "a program started by the agent crashed: \(what)" : "programs started by the agent crashed \(crashes.count) times, first \(what)")
            + "; crash reports of agent runs are kept off this Mac's desktop"
        return (note, breaker.map {
            "the gateway ended the run: a program the agent keeps starting crashed \($0.crashes) times within \($0.seconds) seconds (\(what)). "
                + "On the Mac gateway GUI programs and browsers, also headless Chromium, cannot start inside the agent's sandbox: run such tests from your own session"
        })
    }
}

extension Router {
    /// The guard's findings after a run: logged, and one line to the caller's minigw (WORKTREE-NOTE, without waiting for it). Returns the breaker's error.
    func crashReport(_ g: CrashGuard, rid: String, agent: String, session: String) -> String? {
        let (note, breaker) = g.finish(rid: rid, agent: agent)
        if let note, !session.isEmpty { Task { await Self.shares.note(session: session, note) } }
        return breaker
    }
}
