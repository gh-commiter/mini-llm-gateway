// A test program for the crash guard (#195), never shipped: crashes or not on request, so tests simulate an agent whose
// commands crash without a real browser.
//   MGCrashTool --ok            exit 0
//   MGCrashTool --abort         SIGABRT (abort)
//   MGCrashTool --segv          SIGSEGV (a bad write)
//   MGCrashTool --exit N        exit N
//   MGCrashTool --term          killed by SIGTERM
//   MGCrashTool --echo          stdin to stdout, "stderr line" to stderr, exit 0
//   MGCrashTool --hang          sleep until killed
//   MGCrashTool --spawn N MODE  start N children in MODE (one per 100 ms), wait for them, exit 0
//   MGCrashTool --badaccess     point EXC_BAD_ACCESS at the inherited crash port, then a bad write (one real crash follows)
//   MGCrashTool --forge N       send N forged crash messages (the kernel's exact layout) to the inherited crash port, exit 0
#include <errno.h>
#include <mach/mach.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

extern char **environ;

int main(int argc, char **argv) {
    const char *m = argc > 1 ? argv[1] : "";
    if (!strcmp(m, "--ok")) return 0;
    if (!strcmp(m, "--abort")) abort();
    if (!strcmp(m, "--segv")) { volatile int *p = (int *)8; *p = 1; return 1; }
    if (!strcmp(m, "--exit") && argc > 2) return atoi(argv[2]);
    if (!strcmp(m, "--term")) { raise(SIGTERM); return 1; }
    if (!strcmp(m, "--echo")) {
        char buf[4096];
        ssize_t n;
        while ((n = read(0, buf, sizeof buf)) > 0) fwrite(buf, 1, (size_t)n, stdout);
        fprintf(stderr, "stderr line\n");
        return 0;
    }
    if (!strcmp(m, "--badaccess")) {
        mach_port_t ports[EXC_TYPES_COUNT];
        exception_mask_t masks[EXC_TYPES_COUNT];
        exception_behavior_t behaviors[EXC_TYPES_COUNT];
        thread_state_flavor_t flavors[EXC_TYPES_COUNT];
        mach_msg_type_number_t n = EXC_TYPES_COUNT;
        if (task_get_exception_ports(mach_task_self(), EXC_MASK_CRASH, masks, &n, ports, behaviors, flavors) || n == 0 || !MACH_PORT_VALID(ports[0])) return 4;
        if (task_set_exception_ports(mach_task_self(), EXC_MASK_BAD_ACCESS, ports[0], EXCEPTION_IDENTITY_PROTECTED | MACH_EXCEPTION_CODES, THREAD_STATE_NONE)) return 5;
        volatile int *p = (int *)8; *p = 1;
        return 1;
    }
    if (!strcmp(m, "--forge") && argc > 2) {
        mach_port_t ports[EXC_TYPES_COUNT];
        exception_mask_t masks[EXC_TYPES_COUNT];
        exception_behavior_t behaviors[EXC_TYPES_COUNT];
        thread_state_flavor_t flavors[EXC_TYPES_COUNT];
        mach_msg_type_number_t n = EXC_TYPES_COUNT;
        if (task_get_exception_ports(mach_task_self(), EXC_MASK_CRASH, masks, &n, ports, behaviors, flavors) || n == 0 || !MACH_PORT_VALID(ports[0])) return 4;
        mach_port_t token, reply;
        mach_port_allocate(mach_task_self(), MACH_PORT_RIGHT_RECEIVE, &token);
        mach_port_allocate(mach_task_self(), MACH_PORT_RIGHT_RECEIVE, &reply);
#pragma pack(push, 4)
        struct {
            mach_msg_header_t head; mach_msg_body_t body; mach_msg_port_descriptor_t token; NDR_record_t ndr;
            uint64_t thread_id; exception_type_t exception; mach_msg_type_number_t code_count; int64_t code[2];
        } f;
#pragma pack(pop)
        for (int i = 0; i < atoi(argv[2]); i++) {
            memset(&f, 0, sizeof f);
            f.head.msgh_bits = MACH_MSGH_BITS(MACH_MSG_TYPE_COPY_SEND, MACH_MSG_TYPE_MAKE_SEND_ONCE) | MACH_MSGH_BITS_COMPLEX;
            f.head.msgh_size = sizeof f;
            f.head.msgh_remote_port = ports[0];
            f.head.msgh_local_port = reply;
            f.head.msgh_id = 2408;
            f.body.msgh_descriptor_count = 1;
            f.token.name = token;
            f.token.disposition = MACH_MSG_TYPE_MAKE_SEND;
            f.token.type = MACH_MSG_PORT_DESCRIPTOR;
            f.ndr = NDR_record;
            f.exception = EXC_CRASH;
            f.code_count = 2;
            f.code[0] = (int64_t)SIGABRT << 24;
            if (mach_msg(&f.head, MACH_SEND_MSG, sizeof f, 0, MACH_PORT_NULL, MACH_MSG_TIMEOUT_NONE, MACH_PORT_NULL)) return 5;
        }
        return 0;
    }
    if (!strcmp(m, "--hang")) { for (;;) pause(); }
    if (!strcmp(m, "--spawn") && argc > 3) {
        int n = atoi(argv[2]);
        for (int i = 0; i < n; i++) {
            pid_t pid;
            if (posix_spawn(&pid, argv[0], NULL, NULL, (char *[]){argv[0], argv[3], NULL}, environ) != 0) return 3;
            usleep(100000);
        }
        while (wait(NULL) > 0 || errno == EINTR) {}
        return 0;
    }
    fprintf(stderr, "usage: MGCrashTool --ok|--abort|--segv|--exit N|--term|--echo|--hang|--spawn N MODE|--forge N|--badaccess\n");
    return 2;
}
