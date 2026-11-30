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
#include <errno.h>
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
    fprintf(stderr, "usage: MGCrashTool --ok|--abort|--segv|--exit N|--term|--echo|--hang|--spawn N MODE\n");
    return 2;
}
