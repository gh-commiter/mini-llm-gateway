import Foundation
import os

/// #195: every agent run and `minigw run` of the Mac app starts under minigw-guard (Sources/MGGuard, Contents/Helpers). Crashes of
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

    /// The app runs without its guard (Contents/Helpers/minigw-guard missing or not executable): runs start unguarded. Outside an app bundle that is expected.
    static var missing: Bool { bundled == nil && Bundle.main.bundleURL.pathExtension == "app" }
    static let missingLine = "the crash guard (Contents/Helpers/minigw-guard) is missing: agent runs start without it and their crashes reach the system crash reporter; reinstall Mini Gateway"

    /// At most this many crash lines of one run go to the log; the rest only as a count.
    static let maxLogged = 20

    /// One crash. `path`: the program's path, cut to its last 256 bytes by the guard; `exception` and `codes` as the kernel sent them.
    struct Crash: Equatable { let time: Date; let pid: Int32; let signal: Int; let exception: Int; let codes: (String, String); let name: String; let path: String
        static func == (a: Crash, b: Crash) -> Bool { a.time == b.time && a.pid == b.pid && a.signal == b.signal && a.exception == b.exception && a.codes == b.codes && a.name == b.name && a.path == b.path }
    }

    let helper: String?, report: URL

    /// Tests only: the guard of the package's own build for the runs started in this task (outside an app bundle there is none).
    @TaskLocal static var testHelper: String?

    /// `dir`: a gateway folder the agents cannot write (Scratch/tmp).
    init(dir: URL, helper: String? = CrashGuard.testHelper ?? CrashGuard.bundled) {
        self.helper = helper
        report = dir.appendingPathComponent("crashes-\(UUID().uuidString)")
    }

    /// The command as the gateway starts it: under the guard, or unchanged without one.
    func wrap(_ exe: String, _ args: [String]) -> (exe: String, args: [String]) {
        guard let helper else { return (exe, args) }
        return (helper, [report.path, exe] + args)
    }

    /// What the guard recorded: the crashes ("crash <time> <pid> <signal> <exception> <code0> <code1> <name>\t<path>"), and the breaker's limit when it
    /// ended the run ("breaker <time> <crashes> <seconds>"). Decoded leniently: one bad byte never hides the rest (the guard writes printable ASCII only).
    func read() -> (crashes: [Crash], breaker: (crashes: Int, seconds: Int)?) {
        let text = String(decoding: (try? Data(contentsOf: report)) ?? Data(), as: UTF8.self)
        var crashes: [Crash] = [], breaker: (Int, Int)?
        for line in text.split(separator: "\n") {
            let f = line.split(separator: " ", maxSplits: 7).map(String.init)
            if f.first == "crash", f.count == 8, let t = Double(f[1]), let pid = Int32(f[2]), let sig = Int(f[3]), let exc = Int(f[4]) {
                let np = f[7].split(separator: "\t", maxSplits: 1, omittingEmptySubsequences: false).map(String.init)
                crashes.append(Crash(time: Date(timeIntervalSince1970: t), pid: pid, signal: sig, exception: exc, codes: (f[5], f[6]), name: np[0], path: np.count > 1 ? np[1] : "?"))
            } else if f.first == "breaker", f.count >= 4, let n = Int(f[2]), let s = Int(f[3]) {
                breaker = (n, s)
            }
        }
        return (crashes, breaker)
    }

    /// The run chose the name: in the caller's note and the error only [A-Za-z0-9._-], every other character '?' (no JSON, no words with spaces).
    static func safeName(_ name: String) -> String {
        String(name.unicodeScalars.map { $0.isASCII && (CharacterSet.alphanumerics.contains($0) || "._-".unicodeScalars.contains($0)) ? Character($0) : "?" })
    }

    /// App start: report files that a gateway which quit mid-run left in `tmp` (names and paths of crashed programs). Only
    /// `crashes-<UUID>`, only plain files (lstat: a link is removed itself, never followed), only in that folder.
    static func cleanupReports(_ tmp: URL) {
        let fm = FileManager.default
        for n in (try? fm.contentsOfDirectory(atPath: tmp.path)) ?? [] where n.hasPrefix("crashes-") && UUID(uuidString: String(n.dropFirst(8))) != nil {
            let p = tmp.appendingPathComponent(n).path
            var st = stat()
            if lstat(p, &st) == 0, st.st_mode & S_IFMT == S_IFREG { unlink(p) }
        }
    }

    /// The breaker ended the run: the request fails with this text as 502 api_error, never classified as an agent's error.
    struct Breaker: Error { let message: String }

    /// After the run: one log line per crash (name, pid, signal, time: no arguments or environment), the line for the caller (nil without crashes)
    /// and the breaker's error (nil when it did not end the run). The report file is removed.
    func finish(rid: String, agent: String) -> (note: String?, breaker: String?) {
        let (crashes, breaker) = read()
        try? FileManager.default.removeItem(at: report)
        for c in crashes.prefix(Self.maxLogged) {
            Self.log.error("\(rid, privacy: .public) \(agent, privacy: .public): a program it started crashed: \(c.name, privacy: .public) pid=\(c.pid) signal=\(c.signal) exception=\(c.exception) codes=\(c.codes.0, privacy: .public),\(c.codes.1, privacy: .public) at=\(c.time.ISO8601Format(), privacy: .public) path=\(c.path, privacy: .public)")
        }
        if crashes.count > Self.maxLogged { Self.log.error("\(rid, privacy: .public) \(agent, privacy: .public): \(crashes.count - Self.maxLogged) more crashes not logged") }
        guard let first = crashes.first else { return (nil, nil) }
        let what = "\(Self.safeName(first.name)) (signal \(first.signal))"
        let note = (crashes.count == 1 ? "a program started by the agent crashed: \(what)" : "programs started by the agent crashed \(crashes.count) times, first \(what)")
            + "; crash reports of agent runs are kept off this Mac's desktop"
        return (note, breaker.map {
            "the gateway ended the run: a program the agent keeps starting crashed \($0.crashes) times within \($0.seconds) seconds (\(what)). "
                + "On the Mac gateway GUI programs and browsers, also headless Chromium, cannot start inside the agent's sandbox: run such tests from your own session"
        })
    }
}

extension Router {
    /// App start: the crash records a gateway that quit mid-run left in Scratch/tmp (CrashGuard.cleanupReports).
    public static func cleanupCrashReports(_ tmp: URL) { CrashGuard.cleanupReports(tmp) }

    /// App start: one error line when the app has no guard (also in `status.crashGuard`).
    public static func checkCrashGuard() {
        if CrashGuard.missing { CrashGuard.log.error("\(CrashGuard.missingLine, privacy: .public)") }
    }

    /// The guard's findings after a run: logged, and one line to the caller's minigw (WORKTREE-NOTE, without waiting for it). Returns the breaker's error.
    func crashReport(_ g: CrashGuard, rid: String, agent: String, session: String) -> String? {
        let (note, breaker) = g.finish(rid: rid, agent: agent)
        if let note, !session.isEmpty { Task { await Self.shares.note(session: session, note) } }
        return breaker
    }
}
