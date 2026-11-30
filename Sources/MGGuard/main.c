// minigw-guard (#195): runs one agent command so that crashes anywhere in its process tree come here, not to the system
// crash reporter. usage: minigw-guard <report-file> <program> [args...]
//
// The child is started with a crash exception port (EXC_MASK_CRASH) that every descendant inherits, also through
// sandbox-exec and Codex's sandbox (a program that sets its own handler, such as Crashpad, takes its crashes away). For each
// crash one line goes to <report-file> (a new file: O_EXCL):
//   crash <unix time> <pid> <signal> <exception> <code0> <code1> <name>\t<path>
// (no arguments, environment or stack: arguments can carry secrets). After BREAKER_CRASHES crashes within BREAKER_SECONDS
// the guard writes "breaker <unix time> <crashes> <seconds>", writes nothing more, and ends the tree the way the gateway's
// cancel does (SIGTERM to the process group, SIGKILL 5 s later; that SIGKILL ends the guard too).
//
// Everything else passes through: stdin, stdout and stderr are the child's (the guard keeps no copy), the process group is
// the one the gateway made for the guard, and the guard exits with the child's status. A child killed by a signal ends the
// guard with the same signal, except a crash signal (its core-dump kind): re-raising that here would write the very crash
// report the guard exists to prevent, so the guard exits with 128 + signal (what the gateway's minigw run reports for a
// signal anyway). The guard's own crash still reaches the system crash reporter: the port is set on the child only.
#include <errno.h>
#include <fcntl.h>
#include <libproc.h>
#include <mach/mach.h>
#include <pthread.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/param.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define BREAKER_CRASHES 10
#define BREAKER_SECONDS 60
#define BREAKER_KILL_AFTER 5  // as Native.terminateGroup: SIGTERM, then SIGKILL
#define PATH_KEPT 256          // at most this many bytes of a program path in the report

extern char **environ;

static mach_port_t port;
static int report = -1;
static pid_t child;

// mach_exception_raise_identity_protected (EXCEPTION_IDENTITY_PROTECTED | MACH_EXCEPTION_CODES), as the kernel sends it:
// an identity token instead of the crashed task's control port. EXCEPTION_DEFAULT (task and thread ports) is refused for
// hardened system programs (/bin/echo, /usr/bin/sandbox-exec ...): the kernel kills the process that set the port.
#define RAISE_IDENTITY_PROTECTED 2408
#pragma pack(push, 4)
typedef struct {
    mach_msg_header_t head;
    mach_msg_body_t body;
    mach_msg_port_descriptor_t token;
    NDR_record_t ndr;
    uint64_t thread_id;
    exception_type_t exception;
    mach_msg_type_number_t code_count;
    int64_t code[2];
} raise_msg;
#pragma pack(pop)

static void put(const char *line) {
    if (report >= 0) (void)write(report, line, strlen(line));
}

// Printable ASCII only: control characters, DEL and every byte of a (possibly cut) UTF-8 sequence become '?'.
static void clean(char *s) {
    for (unsigned char *c = (unsigned char *)s; *c; c++) if (*c < 0x20 || *c >= 0x7f) *c = '?';
}

static void *end_tree(void *unused) {
    (void)unused;
    // the gateway made the guard a group leader; never signal a group that is not ours
    if (getpgrp() == getpid()) kill(-getpgrp(), SIGTERM); else kill(child, SIGTERM);
    sleep(BREAKER_KILL_AFTER);
    if (getpgrp() == getpid()) kill(-getpgrp(), SIGKILL); else kill(child, SIGKILL);
    return NULL;
}

// A real crash message: exactly the kernel's layout, and sent by the kernel. Any process of the run can get a send right
// to the port (task_get_exception_ports) and send its own; the audit trailer names the sender, and kernel exception
// messages carry pid 0 there (measured on macOS 27: id 2408, size 80, audit pid 0, euid 0).
static int from_kernel(const raise_msg *m) {
    if (m->head.msgh_id != RAISE_IDENTITY_PROTECTED || !(m->head.msgh_bits & MACH_MSGH_BITS_COMPLEX) ||
        m->head.msgh_size != sizeof(raise_msg) || m->body.msgh_descriptor_count != 1 ||
        m->token.type != MACH_MSG_PORT_DESCRIPTOR || m->code_count != 2) return 0;
    const mach_msg_audit_trailer_t *t = (const void *)((const char *)m + m->head.msgh_size);
    return t->msgh_trailer_size >= sizeof(mach_msg_audit_trailer_t) && t->msgh_audit.val[5] == 0;  // val[5]: the pid (audit_token_to_pid, without linking libbsm)
}

static void *receive(void *unused) {
    (void)unused;
    time_t times[BREAKER_CRASHES] = {0};
    int count = 0, tripped = 0;
    for (;;) {
        union { raise_msg m; char buf[4096]; } in;
        if (mach_msg(&in.m.head, MACH_RCV_MSG | MACH_RCV_TRAILER_TYPE(MACH_MSG_TRAILER_FORMAT_0) | MACH_RCV_TRAILER_ELEMENTS(MACH_RCV_TRAILER_AUDIT),
                     0, sizeof in, port, MACH_MSG_TIMEOUT_NONE, MACH_PORT_NULL) != MACH_MSG_SUCCESS) continue;
        if (!from_kernel(&in.m)) {  // forged or unknown: release everything it carried (its reply right too), no reply, not counted
            mach_msg_destroy(&in.m.head);
            continue;
        }
        time_t now = time(NULL);
        // Only a crash counts. A process of the run can point another exception type (a bad access, say) at this port: the
        // kernel's message is real but no crash; KERN_FAILURE lets the kernel go on as without the guard.
        int crash = in.m.exception == EXC_CRASH;
        if (crash && !tripped) {  // after the breaker nothing more is written: the run is being ended anyway
            pid_t pid = 0;
            mach_port_t task = MACH_PORT_NULL;  // the name port: enough for the pid, no control over the task
            if (task_identity_token_get_task_port(in.m.token.name, TASK_FLAVOR_NAME, &task) == KERN_SUCCESS) {
                pid_for_task(task, &pid);
                mach_port_deallocate(mach_task_self(), task);
            }
            int sig = (int)((in.m.code[0] >> 24) & 0xff);
            char name[2 * MAXCOMLEN + 1] = "?", path[PROC_PIDPATHINFO_MAXSIZE] = "?";
            if (pid <= 0 || proc_name(pid, name, sizeof name) <= 0) strcpy(name, "?");
            if (pid <= 0 || proc_pidpath(pid, path, sizeof path) <= 0) strcpy(path, "?");
            clean(name);
            clean(path);
            size_t n = strlen(path);
            const char *tail = n > PATH_KEPT ? path + n - PATH_KEPT : path;  // the end of a long path says most
            // name and path are separated by a tab (clean() leaves none in either): the name may hold spaces, the path is last
            char line[128 + sizeof name + PATH_KEPT];
            snprintf(line, sizeof line, "crash %ld %d %d %d 0x%llx 0x%llx %s\t%s%s\n", (long)now, pid, sig, in.m.exception,
                     (unsigned long long)in.m.code[0], (unsigned long long)in.m.code[1], name, tail == path ? "" : "...", tail);
            put(line);
        }
        mach_port_deallocate(mach_task_self(), in.m.token.name);  // the right the kernel gave us
        // the reply lets the dying process finish (without it, it hangs); never blocking, and destroyed if it cannot go
        struct { mach_msg_header_t head; NDR_record_t ndr; kern_return_t ret; } out = {0};
        out.head.msgh_bits = MACH_MSGH_BITS(MACH_MSGH_BITS_REMOTE(in.m.head.msgh_bits), 0);
        out.head.msgh_remote_port = in.m.head.msgh_remote_port;
        out.head.msgh_id = in.m.head.msgh_id + 100;
        out.head.msgh_size = sizeof out;
        out.ndr = NDR_record;
        out.ret = crash ? KERN_SUCCESS : KERN_FAILURE;
        if (mach_msg(&out.head, MACH_SEND_MSG | MACH_SEND_TIMEOUT, sizeof out, 0, MACH_PORT_NULL, 0, MACH_PORT_NULL) != MACH_MSG_SUCCESS)
            mach_msg_destroy(&out.head);
        if (tripped || !crash) continue;
        times[count % BREAKER_CRASHES] = now;
        count++;
        if (count >= BREAKER_CRASHES && now - times[count % BREAKER_CRASHES] < BREAKER_SECONDS) {
            tripped = 1;
            char line[64];
            snprintf(line, sizeof line, "breaker %ld %d %d\n", (long)now, BREAKER_CRASHES, BREAKER_SECONDS);
            put(line);
            pthread_t t;
            if (pthread_create(&t, NULL, end_tree, NULL) != 0) end_tree(NULL);  // no thread: end the tree here (replies wait meanwhile)
        }
    }
    return NULL;
}

static int crash_signal(int sig) {
    switch (sig) {
    case SIGQUIT: case SIGILL: case SIGTRAP: case SIGABRT: case SIGEMT: case SIGFPE: case SIGBUS: case SIGSEGV: case SIGSYS: return 1;
    default: return 0;
    }
}

int main(int argc, char **argv) {
    if (argc < 3) { fprintf(stderr, "usage: minigw-guard <report-file> <program> [args...]\n"); return 125; }
    report = open(argv[1], O_WRONLY | O_CREAT | O_EXCL | O_APPEND | O_NOFOLLOW | O_CLOEXEC, 0600);
    if (report < 0) { fprintf(stderr, "minigw-guard: cannot open the report file: %s\n", strerror(errno)); return 125; }
    if (mach_port_allocate(mach_task_self(), MACH_PORT_RIGHT_RECEIVE, &port) ||
        mach_port_insert_right(mach_task_self(), port, port, MACH_MSG_TYPE_MAKE_SEND)) { fprintf(stderr, "minigw-guard: no port\n"); return 125; }

    // The gateway signals the whole group (cancel, end of run): the child gets those signals itself. The guard ignores
    // them and keeps waiting, so it ends after the child with the child's status; the child gets them as the guard got them.
    static const int passed[] = {SIGHUP, SIGINT, SIGQUIT, SIGTERM};
    sigset_t defaults;
    sigemptyset(&defaults);
    for (size_t i = 0; i < sizeof passed / sizeof *passed; i++) {
        struct sigaction old;
        if (sigaction(passed[i], NULL, &old) == 0 && old.sa_handler == SIG_DFL) sigaddset(&defaults, passed[i]);
        signal(passed[i], SIG_IGN);
    }

    // The receiver first: a child with the port and nobody answering would leave every crashing process of the run hanging.
    pthread_t t;
    if (pthread_create(&t, NULL, receive, NULL) != 0) { fprintf(stderr, "minigw-guard: cannot start its receiver\n"); return 125; }

    posix_spawnattr_t attr;
    posix_spawnattr_init(&attr);
    posix_spawnattr_setflags(&attr, POSIX_SPAWN_SETSIGDEF);
    posix_spawnattr_setsigdefault(&attr, &defaults);
    int e = posix_spawnattr_setexceptionports_np(&attr, EXC_MASK_CRASH, port, EXCEPTION_IDENTITY_PROTECTED | MACH_EXCEPTION_CODES, THREAD_STATE_NONE);
    if (e == 0) e = posix_spawnp(&child, argv[2], NULL, &attr, argv + 2, environ);
    posix_spawnattr_destroy(&attr);
    if (e) { fprintf(stderr, "minigw-guard: cannot start %s: %s\n", argv[2], strerror(e)); return 127; }

    // The child holds the streams now: without the guard's copies a reader sees EOF exactly when it would without the guard.
    int null = open("/dev/null", O_RDWR);
    if (null >= 0) { dup2(null, 0); dup2(null, 1); dup2(null, 2); if (null > 2) close(null); }

    int st;
    while (waitpid(child, &st, 0) == -1 && errno == EINTR) {}
    if (WIFEXITED(st)) return WEXITSTATUS(st);
    int sig = WTERMSIG(st);
    if (crash_signal(sig)) return 128 + sig;
    signal(sig, SIG_DFL);
    sigset_t one;
    sigemptyset(&one);
    sigaddset(&one, sig);
    sigprocmask(SIG_UNBLOCK, &one, NULL);
    raise(sig);
    return 128 + sig;
}
