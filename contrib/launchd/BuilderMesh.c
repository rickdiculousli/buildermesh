/*
 * BuilderMesh — minimal macOS .app launcher for `bmesh serve`.
 *
 * Spawns `bmesh` as a child via posix_spawn (instead of exec) and stays alive
 * forwarding signals so macOS TCC attributes Automation (AppleEvents) and
 * Login Items to `BuilderMesh.app`, even across `bmesh serve` self-reexecs.
 */
#include <errno.h>
#include <limits.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

extern char **environ;

static volatile sig_atomic_t g_child_pid = 0;

static void forward_signal(int sig) {
    pid_t pid = (pid_t)g_child_pid;
    if (pid > 0) {
        kill(pid, sig);
    }
}

int main(int argc, char *argv[]) {
    const char *bmesh_bin = getenv("BMESH_BIN");
    char default_bin[PATH_MAX];
    if (!bmesh_bin || bmesh_bin[0] == '\0') {
        const char *home = getenv("HOME");
        if (!home || home[0] == '\0') {
            fprintf(stderr, "BuilderMesh: HOME is not set and BMESH_BIN is unset\n");
            return 2;
        }
        int n = snprintf(default_bin, sizeof(default_bin), "%s/.local/bin/bmesh", home);
        if (n < 0 || (size_t)n >= sizeof(default_bin)) {
            fprintf(stderr, "BuilderMesh: path too long\n");
            return 2;
        }
        bmesh_bin = default_bin;
    }

    int child_argc = (argc > 1) ? argc : 2;
    char **child_argv = calloc((size_t)child_argc + 1, sizeof(char *));
    if (!child_argv) {
        perror("BuilderMesh: calloc");
        return 1;
    }
    child_argv[0] = (char *)bmesh_bin;
    if (argc > 1) {
        for (int i = 1; i < argc; i++) {
            child_argv[i] = argv[i];
        }
    } else {
        child_argv[1] = "serve";
    }

    struct sigaction sa;
    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = forward_signal;
    sigemptyset(&sa.sa_mask);
    sigaction(SIGTERM, &sa, NULL);
    sigaction(SIGINT, &sa, NULL);
    sigaction(SIGHUP, &sa, NULL);

    pid_t pid = 0;
    int rc = posix_spawn(&pid, bmesh_bin, NULL, NULL, child_argv, environ);
    free(child_argv);
    if (rc != 0) {
        fprintf(stderr, "BuilderMesh: posix_spawn(%s): %s\n", bmesh_bin, strerror(rc));
        return 127;
    }
    g_child_pid = pid;

    int status = 0;
    while (waitpid(pid, &status, 0) < 0) {
        if (errno == EINTR) {
            continue;
        }
        perror("BuilderMesh: waitpid");
        return 1;
    }

    if (WIFEXITED(status)) {
        return WEXITSTATUS(status);
    }
    if (WIFSIGNALED(status)) {
        return 128 + WTERMSIG(status);
    }
    return 1;
}
