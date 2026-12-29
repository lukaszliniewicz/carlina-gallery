/* Starts a program with hardly any rights, for programs that open photos. A photo made
 * to break one of them must not reach the key and the database of the gallery.
 *
 *   carlina-confine [-r PATH]... [-w FOLDER]... PROGRAM [ARGUMENT]...
 *   carlina-confine --check
 *
 * PROGRAM can read the libraries and programs of the system, every PATH, and every
 * FOLDER, in which it can also write. It gets no connection to anything, and cannot
 * touch other programs. It cannot change whom a file belongs to, who may open it, or how
 * old it is. It has to let others go first when the processors are busy.
 * PROGRAM is an absolute path. Exit status 125 says that it was not started.
 *
 * Landlock, which limits the files, is missing in some kernels. The rest then works
 * without it, and --check says so with status 1. */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <linux/audit.h>
#include <linux/filter.h>
#include <linux/landlock.h>
#include <linux/seccomp.h>
#include <stddef.h>
#include <stdio.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>

#if defined(__x86_64__)
#define PROCESSOR AUDIT_ARCH_X86_64
#elif defined(__aarch64__)
#define PROCESSOR AUDIT_ARCH_AARCH64
#else
#error "Add the AUDIT_ARCH of this processor."
#endif

/* These are newer than the headers of some systems. They are the same everywhere. */
#ifndef SYS_fchmodat2
#define SYS_fchmodat2 452
#endif
#ifndef SYS_setxattrat
#define SYS_setxattrat 463
#endif
#ifndef SYS_removexattrat
#define SYS_removexattrat 466
#endif

#define NOT_STARTED 125
#define LENGTH(list) (sizeof(list) / sizeof((list)[0]))

static const __u64 look = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_READ_DIR;
static const __u64 run = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_READ_DIR | LANDLOCK_ACCESS_FS_EXECUTE;
static const __u64 change = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_READ_DIR | LANDLOCK_ACCESS_FS_WRITE_FILE |
	LANDLOCK_ACCESS_FS_TRUNCATE | LANDLOCK_ACCESS_FS_MAKE_REG | LANDLOCK_ACCESS_FS_MAKE_DIR |
	LANDLOCK_ACCESS_FS_REMOVE_FILE | LANDLOCK_ACCESS_FS_REMOVE_DIR;
/* What Landlock can say about a single file. */
static const __u64 of_a_file = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_WRITE_FILE |
	LANDLOCK_ACCESS_FS_TRUNCATE | LANDLOCK_ACCESS_FS_EXECUTE;

static int
failed(const char *what)
{
	fprintf(stderr, "carlina-confine: %s: %s\n", what, strerror(errno));
	return -1;
}

static int
allow(int rules, const char *path, __u64 access)
{
	struct landlock_path_beneath_attr rule = { .allowed_access = access };
	struct stat found;
	int result = -1;

	rule.parent_fd = open(path, O_PATH | O_CLOEXEC);
	if (rule.parent_fd < 0)
		return -1;
	if (fstat(rule.parent_fd, &found) == 0) {
		if (!S_ISDIR(found.st_mode))
			rule.allowed_access &= of_a_file;
		result = (int) syscall(SYS_landlock_add_rule, rules, LANDLOCK_RULE_PATH_BENEATH, &rule, 0);
	}
	close(rule.parent_fd);
	return result;
}

/* Takes away all files but these. The paths of the caller begin at *next. */
static int
limit_files(int version, char **arguments, int *next)
{
	/* Everything that the oldest version knows, and what came later. */
	struct landlock_ruleset_attr all = { .handled_access_fs = (LANDLOCK_ACCESS_FS_MAKE_SYM << 1) - 1 };
	/* ONNX Runtime and OpenMP ask what the processor is like. */
	static const char *const system[] = { "/usr", "/lib", "/lib64", "/etc/ld.so.cache" },
		*const facts[] = { "/proc/cpuinfo", "/sys/devices/system/cpu", "/dev/urandom" };
	int rules = -1;

	if (version >= 2)
		all.handled_access_fs |= LANDLOCK_ACCESS_FS_REFER;
	if (version >= 3)
		all.handled_access_fs |= LANDLOCK_ACCESS_FS_TRUNCATE;
	if (version >= 1) {
		rules = (int) syscall(SYS_landlock_create_ruleset, &all, sizeof(all.handled_access_fs), 0);
		if (rules < 0)
			return failed("Landlock");
		/* Not every system has all of these. */
		for (size_t i = 0; i < LENGTH(system); i++)
			if (allow(rules, system[i], run) != 0 && errno != ENOENT)
				return failed(system[i]);
		for (size_t i = 0; i < LENGTH(facts); i++)
			if (allow(rules, facts[i], look) != 0 && errno != ENOENT)
				return failed(facts[i]);
		if (allow(rules, "/dev/null", (look | change) & all.handled_access_fs) != 0)
			return failed("/dev/null");
	}
	for (; arguments[*next] != NULL && arguments[*next][0] == '-'; *next += 2) {
		const char *option = arguments[*next], *path = arguments[*next + 1];
		int writes = strcmp(option, "-w") == 0;

		if (path == NULL || (!writes && strcmp(option, "-r") != 0)) {
			fprintf(stderr, "usage: carlina-confine [-r PATH]... [-w FOLDER]... PROGRAM [ARGUMENT]...\n");
			return -1;
		}
		if (rules >= 0 && allow(rules, path, (writes ? change : look) & all.handled_access_fs) != 0)
			return failed(path);
	}
	/* It can be somewhere else than those of the system. */
	if (rules >= 0 && arguments[*next] != NULL && allow(rules, arguments[*next], run) != 0)
		return failed(arguments[*next]);
	if (rules >= 0 && syscall(SYS_landlock_restrict_self, rules, 0) != 0)
		return failed("Landlock");
	return 0;
}

/* Takes away connections and everything that reaches into other programs. The database
 * listens on a socket in a folder, about which Landlock says nothing. Nor does it say
 * anything about changing a file by its name without opening it, and before version 3
 * that includes making it empty. Files that are open are only those that it allows. */
static int
limit_calls(void)
{
	static const int refused[] = {
		SYS_socket, SYS_socketpair, SYS_io_uring_setup,
		SYS_ptrace, SYS_process_vm_readv, SYS_process_vm_writev, SYS_pidfd_open, SYS_pidfd_getfd, SYS_pidfd_send_signal,
		SYS_kill, SYS_tkill, SYS_rt_sigqueueinfo, SYS_rt_tgsigqueueinfo,
		SYS_setpriority, SYS_ioprio_set,
		SYS_unshare, SYS_setns, SYS_bpf, SYS_perf_event_open, SYS_userfaultfd, SYS_keyctl, SYS_add_key, SYS_request_key,
		SYS_truncate, SYS_fchmodat, SYS_fchmodat2, SYS_fchownat, SYS_utimensat,
		SYS_setxattr, SYS_lsetxattr, SYS_setxattrat, SYS_removexattr, SYS_lremovexattr, SYS_removexattrat,
#if defined(__x86_64__)
		SYS_chmod, SYS_chown, SYS_lchown, SYS_utime, SYS_utimes, SYS_futimesat,
#endif
	};
	struct sock_filter filter[2 * LENGTH(refused) + 24];
	struct sock_fprog program = { .filter = filter };
	size_t n = 0;

#define ADD(...) filter[n++] = (struct sock_filter) __VA_ARGS__
	const struct sock_filter yes = BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_ALLOW), no = BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_ERRNO | EPERM),
		end = BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_KILL_PROCESS);

	ADD(BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, arch)));
	ADD(BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, PROCESSOR, 1, 0));
	filter[n++] = end;
	ADD(BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, nr)));
#if defined(__x86_64__)
	/* The same calls have other numbers from here on. */
	ADD(BPF_JUMP(BPF_JMP | BPF_JGE | BPF_K, 0x40000000, 0, 1));
	filter[n++] = end;
#endif
	for (size_t i = 0; i < LENGTH(refused); i++) {
		ADD(BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, (__u32) refused[i], 0, 1));
		filter[n++] = no;
	}
	/* A program may end itself, as abort() does. It keeps the number that this one has. */
	ADD(BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_tgkill, 0, 4));
	ADD(BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, args[0])));
	ADD(BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, (__u32) getpid(), 0, 1));
	filter[n++] = yes;
	filter[n++] = no;
	/* It may ask for its own limits. The C library calls it 0 then. */
	ADD(BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_prlimit64, 0, 3));
	ADD(BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, args[0])));
	ADD(BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, 0, 1, 0));
	filter[n++] = no;
	filter[n++] = yes;
#undef ADD
	program.len = (unsigned short) n;
	return prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, &program) == 0 ? 0 : failed("seccomp");
}

int
main(int count, char **arguments)
{
	int version = (int) syscall(SYS_landlock_create_ruleset, NULL, 0, LANDLOCK_CREATE_RULESET_VERSION);
	int next = 1;

	if (count == 2 && strcmp(arguments[1], "--check") == 0) {
		if (version < 1)
			failed("Landlock");
		return version < 1;
	}
	(void) !nice(10);
	if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0) {
		failed("no new rights");
		return NOT_STARTED;
	}
	if (limit_files(version, arguments, &next) != 0 || limit_calls() != 0)
		return NOT_STARTED;
	if (arguments[next] == NULL) {
		fprintf(stderr, "carlina-confine: no program\n");
		return NOT_STARTED;
	}
	execv(arguments[next], arguments + next);
	failed(arguments[next]);
	return NOT_STARTED;
}
