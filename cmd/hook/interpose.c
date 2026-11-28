/*
 * interpose.c —— libdshhook.so 的 C 垫片。
 *
 * 职责（只有三件）：
 *   1. dlsym(RTLD_NEXT) 解析真实 libc 符号；
 *   2. 把 (dirfd, path) 还原成绝对路径、做词法规范化、判定 /mnt/<letter>/*；
 *      命中影子目录前缀时映射回 /mnt/<letter>/*；
 *   3. 命中则调用 dsh_*（Go 核心）；任何失败都回落到真实函数。
 *
 * 业务逻辑（HTTP、memfd、fd 表、缓存、影子目录）全部在 Go 侧。
 *
 * 三个必须遵守的启动期约束（都是实测踩出来的）：
 *   A. 动态加载器会在执行本库的 constructor 之前调用其它库的构造函数，而那些
 *      构造函数可能调用 open/stat 等被我们 interpose 的函数。此时 Go runtime
 *      尚未初始化，调用任何 //export 函数都会永久阻塞在
 *      _cgo_wait_runtime_init_done 上。因此用 g_go_ready 做闸门，Go 侧 init()
 *      会回调 dsh_mark_ready() 把它打开。
 *   B. 路径还原只用裸 syscall（getcwd / readlinkat），绝不递归进被 hook 的 libc。
 *   C. 任何真实符号指针为空（极早期重入）时退化为裸 syscall。
 */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include <dirent.h>
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/types.h>
#include <sys/xattr.h>
#include <unistd.h>

#include "csrc/hook.h"

#ifndef PATH_MAX
#define PATH_MAX 4096
#endif

#define MAX_OUR_FDS 65536

/* Go runtime 是否已经初始化完成（由构造函数主动拉起）。 */
static volatile int g_go_ready;
/* fork 出来的子进程：Go runtime 在 fork 后不可用，必须整体退化为不拦截。 */
static volatile int g_forked_child;
/* -1 未初始化，0 关闭，1 启用。 */
static int g_enabled = -1;
static char g_shadow_root[PATH_MAX];
static unsigned char g_ours[MAX_OUR_FDS];
static pthread_once_t g_once = PTHREAD_ONCE_INIT;
/* 线程局部重入标志：Go 初始化期间再次进入 libc 包装必须直接放行。 */
static __thread int g_tls_ready;

static int (*real_open)(const char *, int, ...);
static int (*real_openat)(int, const char *, int, ...);
static int (*real_close)(int);
static int (*real_stat)(const char *, struct stat *);
static int (*real_lstat)(const char *, struct stat *);
static int (*real_fstat)(int, struct stat *);
static int (*real_fstatat)(int, const char *, struct stat *, int);
static int (*real_statx)(int, const char *, int, unsigned int, struct statx *);
static int (*real_access)(const char *, int);
static int (*real_faccessat)(int, const char *, int, int);
static DIR *(*real_opendir)(const char *);
static int (*real_mkdir)(const char *, mode_t);
static int (*real_symlink)(const char *, const char *);
static int (*real_mkdirat)(int, const char *, mode_t);
static int (*real_rmdir)(const char *);
static int (*real_unlink)(const char *);
static int (*real_unlinkat)(int, const char *, int);
static int (*real_rename)(const char *, const char *);
static int (*real_renameat)(int, const char *, int, const char *);
static int (*real_renameat2)(int, const char *, int, const char *, unsigned int);
static int (*real_truncate)(const char *, off_t);
static int (*real_dup)(int);
static int (*real_dup2)(int, int);
static int (*real_dup3)(int, int, int);
static int (*real_fcntl)(int, int, ...);
static int (*real_fsync)(int);
static int (*real_fdatasync)(int);
static ssize_t (*real_getxattr)(const char *, const char *, void *, size_t);
static ssize_t (*real_lgetxattr)(const char *, const char *, void *, size_t);
static ssize_t (*real_listxattr)(const char *, char *, size_t);
static ssize_t (*real_llistxattr)(const char *, char *, size_t);
static ssize_t (*real_readlink)(const char *, char *, size_t);
static char *(*real_realpath)(const char *, char *);
static char *(*real_realpath_chk)(const char *, char *, size_t);
static ssize_t (*real_readlink_chk)(const char *, char *, size_t, size_t);
static char *(*real_canonicalize_file_name)(const char *);
static int (*real_inotify_add_watch)(int, const char *, uint32_t);
static int (*real_inotify_rm_watch)(int, int);
static ssize_t (*real_readlinkat)(int, const char *, char *, size_t);

static void load_symbols(void) {
#define LOAD(name) real_##name = (__typeof__(real_##name))dlsym(RTLD_NEXT, #name)
	LOAD(open);
	LOAD(openat);
	LOAD(close);
	LOAD(stat);
	LOAD(lstat);
	LOAD(fstat);
	LOAD(fstatat);
	LOAD(statx);
	LOAD(access);
	LOAD(faccessat);
	LOAD(opendir);
	LOAD(mkdir);
	LOAD(symlink);
	LOAD(mkdirat);
	LOAD(rmdir);
	LOAD(unlink);
	LOAD(unlinkat);
	LOAD(rename);
	LOAD(renameat);
	LOAD(renameat2);
	LOAD(truncate);
	LOAD(dup);
	LOAD(dup2);
	LOAD(dup3);
	LOAD(fcntl);
	LOAD(fsync);
	LOAD(fdatasync);
	LOAD(getxattr);
	LOAD(lgetxattr);
	LOAD(listxattr);
	LOAD(llistxattr);
	LOAD(readlink);
	LOAD(readlinkat);
	LOAD(realpath);
	/* 带下划线的 _chk 符号手动加载：LOAD 宏会拼出 real___realpath_chk，名字不对。 */
	real_realpath_chk = (__typeof__(real_realpath_chk))dlsym(RTLD_NEXT, "__realpath_chk");
	real_readlink_chk = (__typeof__(real_readlink_chk))dlsym(RTLD_NEXT, "__readlink_chk");
	LOAD(canonicalize_file_name);
	LOAD(inotify_add_watch);
	LOAD(inotify_rm_watch);
#undef LOAD
}

static inline void ensure_symbols(void) { pthread_once(&g_once, load_symbols); }

/* ---------------- 真实函数回落（符号缺失时用裸 syscall） ---------------- */

static inline int fb_openat(int dirfd, const char *p, int flags, mode_t mode) {
	if (real_openat) {
		return real_openat(dirfd, p, flags, mode);
	}
	return (int)syscall(SYS_openat, dirfd, p, flags, mode);
}

static inline int fb_close(int fd) {
	if (real_close) {
		return real_close(fd);
	}
	return (int)syscall(SYS_close, fd);
}

static inline int fb_stat_at(int dirfd, const char *p, struct stat *st, int follow) {
	int flags = follow ? 0 : AT_SYMLINK_NOFOLLOW;
	if (real_fstatat) {
		return real_fstatat(dirfd, p, st, flags);
	}
	return (int)syscall(SYS_newfstatat, dirfd, p, st, flags);
}

static inline int fb_fstat(int fd, struct stat *st) {
	if (real_fstat) {
		return real_fstat(fd, st);
	}
	return (int)syscall(SYS_fstat, fd, st);
}

static inline int fb_access(int dirfd, const char *p, int mode, int flags) {
	if (real_faccessat) {
		return real_faccessat(dirfd, p, mode, flags);
	}
	return (int)syscall(SYS_faccessat2, dirfd, p, mode, flags);
}

/* ---------------- 路径还原 ---------------- */

static void raw_mark(const char *msg) {
	if (!getenv("DSH_SHIFT_DEBUG")) {
		return;
	}
	(void)!syscall(SYS_write, 2, msg, strlen(msg));
	(void)!syscall(SYS_write, 2, "\n", 1);
}

/* 逐调用跟踪（DSH_SHIFT_TRACE=1），用于定位“某个工具返回 EIO”这类问题。 */
static void trace_call(const char *op, const char *path, int handled, int err) {
	if (!getenv("DSH_SHIFT_TRACE")) {
		return;
	}
	char buf[PATH_MAX + 96];
	int n = snprintf(buf, sizeof(buf), "[dsh-trace] %s(%s) handled=%d errno=%d\n",
	                 op, path ? path : "(null)", handled, err);
	if (n > 0 && (size_t)n < sizeof(buf)) {
		(void)!syscall(SYS_write, 2, buf, (size_t)n);
	}
}

/* 由 Go 的 init() 调用：此后才可以进入 Go。 */
void dsh_mark_ready(void) {
	g_go_ready = 1;
	raw_mark("[dsh-c] go runtime ready");
}

static int read_cwd(char *buf, size_t cap) {
	long r = syscall(SYS_getcwd, buf, cap);
	return r > 0 ? 0 : -1;
}

static int read_dirfd_path(int dirfd, char *buf, size_t cap) {
	char proc[64];
	int len = snprintf(proc, sizeof(proc), "/proc/self/fd/%d", dirfd);
	if (len <= 0 || (size_t)len >= sizeof(proc)) {
		return -1;
	}
	long r = syscall(SYS_readlinkat, AT_FDCWD, proc, buf, cap - 1);
	if (r < 0) {
		return -1;
	}
	buf[r] = 0;
	return 0;
}

/* 词法规范化：折叠 //、./、../。不解析符号链接（Windows 侧软链极少）。 */
static int normalize_abs(const char *in, char *out, size_t cap) {
	size_t o = 0;
	const char *p = in;
	if (!in || in[0] != '/' || cap < 2) {
		return -1;
	}
	out[0] = 0;
	while (*p) {
		while (*p == '/') {
			p++;
		}
		if (!*p) {
			break;
		}
		const char *seg = p;
		while (*p && *p != '/') {
			p++;
		}
		size_t len = (size_t)(p - seg);
		if (len == 1 && seg[0] == '.') {
			continue;
		}
		if (len == 2 && seg[0] == '.' && seg[1] == '.') {
			while (o > 0 && out[o - 1] != '/') {
				o--;
			}
			if (o > 0) {
				o--;
			}
			out[o] = 0;
			continue;
		}
		if (o + len + 2 > cap) {
			return -1;
		}
		out[o++] = '/';
		memcpy(out + o, seg, len);
		o += len;
		out[o] = 0;
	}
	if (o == 0) {
		out[0] = '/';
		out[1] = 0;
	}
	return 0;
}

/* 影子目录路径 → /mnt/<letter>/... */
static void map_shadow(char *p) {
	size_t n = strlen(g_shadow_root);
	if (n == 0 || strlen(p) <= n) {
		return;
	}
	if (strncmp(p, g_shadow_root, n) != 0 || p[n] != '/') {
		return;
	}
	size_t rest = strlen(p + n);
	memmove(p + 4, p + n, rest + 1);
	memcpy(p, "/mnt", 4);
}

static int is_mnt(const char *p) {
	size_t len = strlen(p);
	if (len < 6 || memcmp(p, "/mnt/", 5) != 0) {
		return 0;
	}
	char c = p[5];
	if (!((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'))) {
		return 0;
	}
	if (len > 6 && p[6] != '/') {
		return 0;
	}
	return 1;
}

static int resolve(int dirfd, const char *path, char *out, size_t cap) {
	char joined[PATH_MAX * 2];
	if (!path) {
		return -1;
	}
	if (path[0] == '/') {
		if (strlen(path) >= sizeof(joined)) {
			return -1;
		}
		memcpy(joined, path, strlen(path) + 1);
	} else {
		char base[PATH_MAX];
		if (dirfd == AT_FDCWD) {
			if (read_cwd(base, sizeof(base)) != 0) {
				return -1;
			}
		} else if (read_dirfd_path(dirfd, base, sizeof(base)) != 0) {
			return -1;
		}
		int len = snprintf(joined, sizeof(joined), "%s/%s", base, path);
		if (len <= 0 || (size_t)len >= sizeof(joined)) {
			return -1;
		}
	}
	if (normalize_abs(joined, out, cap) != 0) {
		return -1;
	}
	map_shadow(out);
	return 0;
}

static int resolve_mnt(int dirfd, const char *path, char *out, size_t cap) {
	if (resolve(dirfd, path, out, cap) != 0) {
		return 0;
	}
	return is_mnt(out);
}

/* ---------------- 启用判定 ---------------- */

/*
 * active() 返回 1 表示“本次调用应当交给 Go 处理”。
 * 顺序很重要：先加载符号（Go 无关），再看 Go 是否就绪，最后惰性询问一次配置。
 */
static inline int active(void) {
	ensure_symbols();
	if (!g_go_ready || g_tls_ready || g_forked_child) {
		return 0;
	}
	if (g_enabled < 0) {
		g_tls_ready = 1;
		int enabled = dsh_enabled();
		g_enabled = enabled ? 1 : 0;
		if (g_enabled && !dsh_shadow_root(g_shadow_root, sizeof(g_shadow_root))) {
			g_shadow_root[0] = 0;
		}
		g_tls_ready = 0;
	}
	return g_enabled == 1;
}

static inline int is_ours(int fd) {
	return fd >= 0 && fd < MAX_OUR_FDS && g_ours[fd];
}

static inline void set_ours(int fd, int value) {
	if (fd >= 0 && fd < MAX_OUR_FDS) {
		g_ours[fd] = value ? 1 : 0;
	}
}

/* fork 子进程处理器：Go runtime 不支持 fork 后继续使用，整体退化为直通 libc。 */
static void atfork_child(void) {
	g_forked_child = 1;
}

/* ---------------- open / close / dup ---------------- */

static int intercept_open_at(int dirfd, const char *path, int flags, mode_t mode, int via_openat) {
	char abs[PATH_MAX];
	if ((flags & O_TMPFILE) == O_TMPFILE) {
		return 0;
	}
	if (!resolve_mnt(dirfd, path, abs, sizeof(abs))) {
		return 0;
	}
	int fd = -1, is_dir = 0, err = 0;
	char shadow[PATH_MAX];
	if (!dsh_open(abs, flags, (uint32_t)mode, &fd, &is_dir, shadow, sizeof(shadow), &err)) {
		return 0;
	}
	if (err) {
		trace_call("open", abs, 1, err);
		errno = err;
		return -1;
	}
	if (is_dir) {
		int rflags = flags & ~(O_CREAT | O_EXCL | O_TRUNC);
		if (via_openat) {
			return fb_openat(AT_FDCWD, shadow, rflags, 0);
		}
		if (real_open) {
			return real_open(shadow, rflags, 0);
		}
		return fb_openat(AT_FDCWD, shadow, rflags, 0);
	}
	set_ours(fd, 1);
	return fd;
}

int open(const char *path, int flags, ...) {
	mode_t mode = 0;
	if (flags & (O_CREAT | O_TMPFILE)) {
		va_list ap;
		va_start(ap, flags);
		mode = (mode_t)va_arg(ap, int);
		va_end(ap);
	}
	if (active()) {
		int r = intercept_open_at(AT_FDCWD, path, flags, mode, 0);
		if (r != 0) {
			return r;
		}
	}
	if (real_open) {
		return real_open(path, flags, mode);
	}
	return fb_openat(AT_FDCWD, path, flags, mode);
}

int open64(const char *path, int flags, ...) {
	mode_t mode = 0;
	if (flags & (O_CREAT | O_TMPFILE)) {
		va_list ap;
		va_start(ap, flags);
		mode = (mode_t)va_arg(ap, int);
		va_end(ap);
	}
	if (active()) {
		int r = intercept_open_at(AT_FDCWD, path, flags, mode, 0);
		if (r != 0) {
			return r;
		}
	}
	if (real_open) {
		return real_open(path, flags, mode);
	}
	return fb_openat(AT_FDCWD, path, flags, mode);
}

int openat(int dirfd, const char *path, int flags, ...) {
	mode_t mode = 0;
	if (flags & (O_CREAT | O_TMPFILE)) {
		va_list ap;
		va_start(ap, flags);
		mode = (mode_t)va_arg(ap, int);
		va_end(ap);
	}
	if (active()) {
		int r = intercept_open_at(dirfd, path, flags, mode, 1);
		if (r != 0) {
			return r;
		}
	}
	return fb_openat(dirfd, path, flags, mode);
}

int openat64(int dirfd, const char *path, int flags, ...) {
	mode_t mode = 0;
	if (flags & (O_CREAT | O_TMPFILE)) {
		va_list ap;
		va_start(ap, flags);
		mode = (mode_t)va_arg(ap, int);
		va_end(ap);
	}
	if (active()) {
		int r = intercept_open_at(dirfd, path, flags, mode, 1);
		if (r != 0) {
			return r;
		}
	}
	return fb_openat(dirfd, path, flags, mode);
}

/* _FORTIFY_SOURCE 打开的代码使用这两个入口。 */
int __open_2(const char *path, int flags) { return open(path, flags); }
int __openat_2(int dirfd, const char *path, int flags) { return openat(dirfd, path, flags); }

int close(int fd) {
	if (active() && is_ours(fd)) {
		int err = 0;
		if (dsh_close(fd, &err)) {
			set_ours(fd, 0);
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	return fb_close(fd);
}

int dup(int fd) {
	int r = real_dup ? real_dup(fd) : (int)syscall(SYS_dup, fd);
	if (r >= 0 && active() && is_ours(fd) && dsh_dup(fd, r)) {
		set_ours(r, 1);
	}
	return r;
}

int dup2(int oldfd, int newfd) {
	if (oldfd == newfd) {
		return real_dup2 ? real_dup2(oldfd, newfd) : (int)syscall(SYS_dup2, oldfd, newfd);
	}
	if (active() && is_ours(newfd)) {
		close(newfd); /* 触发回写并释放登记 */
	}
	int r = real_dup2 ? real_dup2(oldfd, newfd) : (int)syscall(SYS_dup2, oldfd, newfd);
	if (r >= 0 && active() && is_ours(oldfd) && dsh_dup(oldfd, r)) {
		set_ours(r, 1);
	}
	return r;
}

int dup3(int oldfd, int newfd, int flags) {
	if (oldfd == newfd) {
		errno = EINVAL;
		return -1;
	}
	if (active() && is_ours(newfd)) {
		close(newfd);
	}
	int r = real_dup3 ? real_dup3(oldfd, newfd, flags) : (int)syscall(SYS_dup3, oldfd, newfd, flags);
	if (r >= 0 && active() && is_ours(oldfd) && dsh_dup(oldfd, r)) {
		set_ours(r, 1);
	}
	return r;
}

int fcntl(int fd, int cmd, ...) {
	va_list ap;
	va_start(ap, cmd);
	long arg = va_arg(ap, long);
	va_end(ap);
	int r;
	if (real_fcntl) {
		r = real_fcntl(fd, cmd, arg);
	} else {
		r = (int)syscall(SYS_fcntl, fd, cmd, arg);
	}
	if (r >= 0 && active() && is_ours(fd) && (cmd == F_DUPFD || cmd == F_DUPFD_CLOEXEC)) {
		if (dsh_dup(fd, r)) {
			set_ours(r, 1);
		}
	}
	return r;
}

/* ---------------- stat 家族 ---------------- */

int stat(const char *path, struct stat *buf) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_stat(abs, 1, buf, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_stat) {
		return real_stat(path, buf);
	}
	return fb_stat_at(AT_FDCWD, path, buf, 1);
}

int lstat(const char *path, struct stat *buf) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_stat(abs, 0, buf, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_lstat) {
		return real_lstat(path, buf);
	}
	return fb_stat_at(AT_FDCWD, path, buf, 0);
}

int fstat(int fd, struct stat *buf) {
	if (active() && is_ours(fd)) {
		int err = 0;
		if (dsh_fstat(fd, buf, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	return fb_fstat(fd, buf);
}

int fstatat(int dirfd, const char *path, struct stat *buf, int flags) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(dirfd, path, abs, sizeof(abs))) {
		int err = 0;
		int follow = (flags & AT_SYMLINK_NOFOLLOW) ? 0 : 1;
		if (dsh_stat(abs, follow, buf, &err)) {
			if (err) {
				trace_call("fstatat", abs, 1, err);
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	return fb_stat_at(dirfd, path, buf, (flags & AT_SYMLINK_NOFOLLOW) ? 0 : 1);
}

int statx(int dirfd, const char *path, int flags, unsigned int mask, struct statx *buf) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(dirfd, path, abs, sizeof(abs))) {
		int err = 0;
		int follow = (flags & AT_SYMLINK_NOFOLLOW) ? 0 : 1;
		if (dsh_statx(abs, follow, buf, &err)) {
			if (err) {
				trace_call("statx", abs, 1, err);
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_statx) {
		return real_statx(dirfd, path, flags, mask, buf);
	}
	errno = ENOSYS;
	return -1;
}

/* glibc 兼容入口（老二进制走这里）。 */
int __xstat(int ver, const char *path, struct stat *buf) { (void)ver; return stat(path, buf); }
int __lxstat(int ver, const char *path, struct stat *buf) { (void)ver; return lstat(path, buf); }
int __fxstat(int ver, int fd, struct stat *buf) { (void)ver; return fstat(fd, buf); }
int __fxstatat(int ver, int dirfd, const char *path, struct stat *buf, int flags) {
	(void)ver;
	return fstatat(dirfd, path, buf, flags);
}

/* LFS 变体：x86_64 上 struct stat64 与 struct stat 布局一致，直接转发。
 *
 * 带 _FILE_OFFSET_BITS=64 编译的程序（git、coreutils 等）引用的就是这些符号；
 * 漏掉它们会让拦截层对最常见的元数据调用“看不见”（实测 git status 完全不加速）。
 */
int stat64(const char *path, struct stat64 *buf) { return stat(path, (struct stat *)buf); }
int lstat64(const char *path, struct stat64 *buf) { return lstat(path, (struct stat *)buf); }
int fstat64(int fd, struct stat64 *buf) { return fstat(fd, (struct stat *)buf); }
int fstatat64(int dirfd, const char *path, struct stat64 *buf, int flags) {
	return fstatat(dirfd, path, (struct stat *)buf, flags);
}
int __xstat64(int ver, const char *path, struct stat64 *buf) {
	(void)ver;
	return stat(path, (struct stat *)buf);
}
int __lxstat64(int ver, const char *path, struct stat64 *buf) {
	(void)ver;
	return lstat(path, (struct stat *)buf);
}
int __fxstat64(int ver, int fd, struct stat64 *buf) {
	(void)ver;
	return fstat(fd, (struct stat *)buf);
}
int __fxstatat64(int ver, int dirfd, const char *path, struct stat64 *buf, int flags) {
	(void)ver;
	return fstatat(dirfd, path, (struct stat *)buf, flags);
}

/* ---------------- realpath / canonicalize_file_name ---------------- */

/* 契约：
 *   - 非 /mnt/<盘> 或 hook 未启用：真实调用。
 *   - 在 /mnt/<盘>、路径存在且不是符号链接：直接返回词法规范化后的绝对路径，
 *     零 9P 往返。glibc 的 realpath 内部会对每一层目录做 readlink（**内部调用，
 *     不受 LD_PRELOAD 影响**），在 9P 上 500µs/次：rg 对每个文件调一次 realpath，
 *     5000 文件就是 2.5s，这是它只有 1.9x 的主因。
 *   - 不存在：按 POSIX 返回 NULL + ENOENT。
 *   - 是符号链接或 stat 失败：交给真实实现，保证语义正确。
 */
static char *dsh_canonical(const char *path, char *resolved) {
	char abs[PATH_MAX];
	if (!active() || !resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		return NULL;
	}
	struct stat st;
	int err = 0;
	if (!dsh_stat(abs, 0, &st, &err) || err != 0 || S_ISLNK(st.st_mode)) {
		return NULL; /* 未知 / 不存在 / 真链接：让真实实现处理 */
	}
	if (resolved) {
		memcpy(resolved, abs, strlen(abs) + 1);
		return resolved;
	}
	char *out = malloc(strlen(abs) + 1);
	if (out) {
		memcpy(out, abs, strlen(abs) + 1);
	}
	return out;
}

char *realpath(const char *path, char *resolved) {
	char *fast = dsh_canonical(path, resolved);
	if (fast) {
		return fast;
	}
	if (real_realpath) {
		return real_realpath(path, resolved);
	}
	errno = ENOSYS;
	return NULL;
}

static int dsh_not_symlink(const char *abs); /* 前置声明：定义在后面 readlink 一节 */

/* _FORTIFY_SOURCE 构建（rg、coreutils、gcc 等）实际调用的是这个符号，
 * 它内部直接走 glibc 私有的 realpath 实现，绕开普通符号拦截。
 * 不接这个符号，前面那个 realpath 拦截等于没写。 */
char *__realpath_chk(const char *path, char *resolved, size_t resolvedlen) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		struct stat st;
		int err = 0;
		if (dsh_stat(abs, 0, &st, &err) && err == 0 && !S_ISLNK(st.st_mode)) {
			size_t need = strlen(abs) + 1;
			if (resolved && need <= resolvedlen) {
				memcpy(resolved, abs, need);
				return resolved;
			}
			if (!resolved) {
				char *out = malloc(need);
				if (out) {
					memcpy(out, abs, need);
				}
				return out;
			}
			/* 缓冲区太小：交给真实实现去报错。 */
		}
	}
	if (real_realpath_chk) {
		return real_realpath_chk(path, resolved, resolvedlen);
	}
	return realpath(path, resolved);
}

/* 同理：__readlink_chk(path, buf, len, buflen)。 */
ssize_t __readlink_chk(const char *path, char *buf, size_t len, size_t buflen) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs)) && dsh_not_symlink(abs)) {
		errno = EINVAL;
		return -1;
	}
	if (real_readlink_chk) {
		return real_readlink_chk(path, buf, len, buflen);
	}
	if (real_readlink) {
		return real_readlink(path, buf, len);
	}
	errno = ENOSYS;
	return -1;
}

char *canonicalize_file_name(const char *path) {
	char *fast = dsh_canonical(path, NULL);
	if (fast) {
		return fast;
	}
	if (real_canonicalize_file_name) {
		return real_canonicalize_file_name(path);
	}
	/* 没有该符号时退回 realpath 语义。 */
	return realpath(path, NULL);
}

/* ---------------- inotify ---------------- */

/* 由 Go 核心实现（见 cmd/hook/inotify.go）：
 *   - 成功：返回真实 inotify 实例上的 wd（watch 挂在影子路径上）；
 *   - 失败：返回 -1，调用方回落到真实 inotify_add_watch，保证语义不变。
 */
int dsh_symlink(const char *target, const char *linkpath, int *out_err);
int dsh_inotify_add(int fd, const char *abs, uint32_t mask);
int dsh_inotify_rm(int fd, int wd);

/* 契约：
 *   - 路径不在 /mnt/<盘>、或 hook 未启用：直接真实调用。
 *   - 在 /mnt/<盘>：把 watch 挂到影子目录里的同名条目上（远端变更由 SSE 驱动改写
 *     影子条目，内核据此投递真实的 IN_* 事件），事件名与真实文件名一致。
 *   - Go 侧任何失败（远端不存在、影子物化失败）→ 回落真实调用，程序拿到 9P 的原生行为。
 */
int inotify_add_watch(int fd, const char *path, uint32_t mask) {
	char abs[PATH_MAX];
	if (active() && path && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int wd = dsh_inotify_add(fd, abs, mask);
		if (wd >= 0) {
			return wd;
		}
	}
	if (real_inotify_add_watch) {
		return real_inotify_add_watch(fd, path, mask);
	}
	errno = ENOSYS;
	return -1;
}

int inotify_rm_watch(int fd, int wd) {
	if (active()) {
		dsh_inotify_rm(fd, wd);
	}
	if (real_inotify_rm_watch) {
		return real_inotify_rm_watch(fd, wd);
	}
	errno = ENOSYS;
	return -1;
}

/* ---------------- readlink / readlinkat ---------------- */

/* 契约：
 *   - 非 /mnt/<盘> 路径、或 hook 未启用：直接真实调用。
 *   - 位于 /mnt/<盘> 且 stat 缓存表明「不是符号链接」：立即返回 EINVAL，
 *     不产生任何 9P 往返。实测 rg 这类工具对每个文件会问两次 readlink，
 *     9P 上每次约 1.7ms，5000 文件就是 17s 的潜在开销（也是它最大的单项成本）。
 *   - 确实是符号链接：交给真实调用（9P），保证语义正确。
 *   - 任何异常（err != 0、未命中）：失败开放，走真实调用。
 */
static int dsh_not_symlink(const char *abs) {
	struct stat st;
	int err = 0;
	if (!dsh_stat(abs, 0, &st, &err)) {
		return 0; /* 未知：不要下结论 */
	}
	if (err) {
		/* 不存在等价于不可能读到链接目标 */
		return err == ENOENT;
	}
	return !S_ISLNK(st.st_mode);
}

ssize_t readlink(const char *path, char *buf, size_t sz) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs)) && dsh_not_symlink(abs)) {
		errno = EINVAL;
		return -1;
	}
	return real_readlink ? real_readlink(path, buf, sz) : (errno = ENOSYS, (ssize_t)-1);
}

ssize_t readlinkat(int dirfd, const char *path, char *buf, size_t sz) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(dirfd, path, abs, sizeof(abs)) && dsh_not_symlink(abs)) {
		errno = EINVAL;
		return -1;
	}
	return real_readlinkat ? real_readlinkat(dirfd, path, buf, sz) : (errno = ENOSYS, (ssize_t)-1);
}

/* ---------------- access ---------------- */

int access(const char *path, int mode) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_access(abs, mode, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_access) {
		return real_access(path, mode);
	}
	return fb_access(AT_FDCWD, path, mode, 0);
}

int faccessat(int dirfd, const char *path, int mode, int flags) {
	char abs[PATH_MAX];
	if (active() && flags == 0 && resolve_mnt(dirfd, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_access(abs, mode, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	return fb_access(dirfd, path, mode, flags);
}

/* ---------------- 目录 ---------------- */

DIR *opendir(const char *path) {
	char abs[PATH_MAX], shadow[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_opendir(abs, shadow, sizeof(shadow), &err)) {
			if (err) {
				trace_call("opendir", abs, 1, err);
				errno = err;
				return NULL;
			}
			if (real_opendir) {
				return real_opendir(shadow);
			}
		}
	}
	if (real_opendir) {
		return real_opendir(path);
	}
	errno = ENOSYS;
	return NULL;
}

/* ---------------- namespace 变更 ---------------- */

/* ---------------- symlink ---------------- */

/* 契约：
 *   - 链接路径不在 /mnt/<盘> 或 hook 未启用：真实调用。
 *   - 在 /mnt/<盘>：走上游 RPC，服务端写成 WSL 兼容的 LX reparse point
 *     （CreateSymbolicLink 需要特权，且相对路径语义与 POSIX 不一致）。
 *   - 服务端拒绝/失败：把 errno 交给程序（两条退路都试过）；传输层失败则回落真实调用。
 */
int symlink(const char *target, const char *linkpath) {
	char abs[PATH_MAX];
	if (active() && target && linkpath &&
	    resolve_mnt(AT_FDCWD, linkpath, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_symlink(target, abs, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_symlink) {
		return real_symlink(target, linkpath);
	}
	return (int)syscall(SYS_symlinkat, target, AT_FDCWD, linkpath);
}

int symlinkat(const char *target, int dirfd, const char *linkpath) {
	char abs[PATH_MAX];
	if (active() && target && linkpath &&
	    resolve_mnt(dirfd, linkpath, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_symlink(target, abs, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	return (int)syscall(SYS_symlinkat, target, dirfd, linkpath);
}

int mkdir(const char *path, mode_t mode) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_mkdir(abs, (uint32_t)mode, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_mkdir) {
		return real_mkdir(path, mode);
	}
	return (int)syscall(SYS_mkdirat, AT_FDCWD, path, mode);
}

int mkdirat(int dirfd, const char *path, mode_t mode) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(dirfd, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_mkdir(abs, (uint32_t)mode, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_mkdirat) {
		return real_mkdirat(dirfd, path, mode);
	}
	return (int)syscall(SYS_mkdirat, dirfd, path, mode);
}

int rmdir(const char *path) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_rmdir(abs, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_rmdir) {
		return real_rmdir(path);
	}
	return (int)syscall(SYS_unlinkat, AT_FDCWD, path, AT_REMOVEDIR);
}

int unlink(const char *path) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_unlink(abs, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_unlink) {
		return real_unlink(path);
	}
	return (int)syscall(SYS_unlinkat, AT_FDCWD, path, 0);
}

int unlinkat(int dirfd, const char *path, int flags) {
	char abs[PATH_MAX];
	if (active() && (flags == 0 || flags == AT_REMOVEDIR) &&
	    resolve_mnt(dirfd, path, abs, sizeof(abs))) {
		int err = 0;
		int handled;
		if (flags == AT_REMOVEDIR) {
			handled = dsh_rmdir(abs, &err);
		} else {
			handled = dsh_unlink(abs, &err);
		}
		if (handled) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_unlinkat) {
		return real_unlinkat(dirfd, path, flags);
	}
	return (int)syscall(SYS_unlinkat, dirfd, path, flags);
}

int rename(const char *from, const char *to) {
	char a[PATH_MAX], b[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, from, a, sizeof(a)) &&
	    resolve_mnt(AT_FDCWD, to, b, sizeof(b))) {
		int err = 0;
		if (dsh_rename(a, b, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_rename) {
		return real_rename(from, to);
	}
	return (int)syscall(SYS_renameat, AT_FDCWD, from, AT_FDCWD, to);
}

int renameat(int fromfd, const char *from, int tofd, const char *to) {
	char a[PATH_MAX], b[PATH_MAX];
	if (active() && resolve_mnt(fromfd, from, a, sizeof(a)) &&
	    resolve_mnt(tofd, to, b, sizeof(b))) {
		int err = 0;
		if (dsh_rename(a, b, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_renameat) {
		return real_renameat(fromfd, from, tofd, to);
	}
	return (int)syscall(SYS_renameat, fromfd, from, tofd, to);
}

int renameat2(int fromfd, const char *from, int tofd, const char *to, unsigned int flags) {
	char a[PATH_MAX], b[PATH_MAX];
	if (active() && flags == 0 && resolve_mnt(fromfd, from, a, sizeof(a)) &&
	    resolve_mnt(tofd, to, b, sizeof(b))) {
		int err = 0;
		if (dsh_rename(a, b, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_renameat2) {
		return real_renameat2(fromfd, from, tofd, to, flags);
	}
	return (int)syscall(SYS_renameat2, fromfd, from, tofd, to, flags);
}

int truncate(const char *path, off_t length) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		int err = 0;
		if (dsh_truncate(abs, (int64_t)length, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_truncate) {
		return real_truncate(path, length);
	}
	return (int)syscall(SYS_truncate, path, length);
}

int truncate64(const char *path, off_t length) { return truncate(path, length); }

int fsync(int fd) {
	if (active() && is_ours(fd)) {
		int err = 0;
		if (dsh_fsync(fd, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_fsync) {
		return real_fsync(fd);
	}
	return (int)syscall(SYS_fsync, fd);
}

int fdatasync(int fd) {
	if (active() && is_ours(fd)) {
		int err = 0;
		if (dsh_fsync(fd, &err)) {
			if (err) {
				errno = err;
				return -1;
			}
			return 0;
		}
	}
	if (real_fdatasync) {
		return real_fdatasync(fd);
	}
	return (int)syscall(SYS_fdatasync, fd);
}

/* ---------------- 扩展属性 ----------------
 *
 * Windows 盘上没有有意义的 POSIX xattr，而 9P 每次 getxattr 要 1.4ms 左右。
 * ls -l、cp -a、rsync 等都会逐文件查询 xattr，这是 9P 上最贵的一类元数据调用。
 * 这里直接返回 ENOTSUP（"本文件系统不支持扩展属性"），语义正确且快几个数量级。
 */
ssize_t getxattr(const char *path, const char *name, void *value, size_t size) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		errno = ENOTSUP;
		return -1;
	}
	return real_getxattr ? real_getxattr(path, name, value, size) : -1;
}

ssize_t lgetxattr(const char *path, const char *name, void *value, size_t size) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		errno = ENOTSUP;
		return -1;
	}
	return real_lgetxattr ? real_lgetxattr(path, name, value, size) : -1;
}

ssize_t listxattr(const char *path, char *list, size_t size) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		errno = ENOTSUP;
		return -1;
	}
	return real_listxattr ? real_listxattr(path, list, size) : -1;
}

ssize_t llistxattr(const char *path, char *list, size_t size) {
	char abs[PATH_MAX];
	if (active() && resolve_mnt(AT_FDCWD, path, abs, sizeof(abs))) {
		errno = ENOTSUP;
		return -1;
	}
	return real_llistxattr ? real_llistxattr(path, list, size) : -1;
}

/* ---------------- 结构体填充（给 Go 调用） ---------------- */

void dsh_fill_stat(struct stat *out, unsigned long long ino, unsigned long long dev,
                   unsigned mode, unsigned nlink, unsigned uid, unsigned gid,
                   long long size, long long blocks, long long blksize,
                   long long atime_s, long long atime_ns,
                   long long mtime_s, long long mtime_ns,
                   long long ctime_s, long long ctime_ns) {
	if (!out) {
		return;
	}
	memset(out, 0, sizeof(*out));
	out->st_ino = (ino_t)ino;
	out->st_dev = (dev_t)dev;
	out->st_mode = (mode_t)mode;
	out->st_nlink = (nlink_t)nlink;
	out->st_uid = (uid_t)uid;
	out->st_gid = (gid_t)gid;
	out->st_size = (off_t)size;
	out->st_blocks = (blkcnt_t)blocks;
	out->st_blksize = (blksize_t)blksize;
	out->st_atim.tv_sec = (time_t)atime_s;
	out->st_atim.tv_nsec = (long)atime_ns;
	out->st_mtim.tv_sec = (time_t)mtime_s;
	out->st_mtim.tv_nsec = (long)mtime_ns;
	out->st_ctim.tv_sec = (time_t)ctime_s;
	out->st_ctim.tv_nsec = (long)ctime_ns;
}

void dsh_fill_statx(struct statx *out, uint32_t mode, uint64_t ino, uint64_t dev,
                    unsigned nlink, unsigned uid, unsigned gid,
                    long long size, long long blocks,
                    long long atime_s, long long atime_ns,
                    long long mtime_s, long long mtime_ns,
                    long long ctime_s, long long ctime_ns) {
	if (!out) {
		return;
	}
	memset(out, 0, sizeof(*out));
	out->stx_mask = STATX_BASIC_STATS;
	out->stx_blksize = 4096;
	out->stx_nlink = (uint32_t)nlink;
	out->stx_uid = (uint32_t)uid;
	out->stx_gid = (uint32_t)gid;
	out->stx_mode = (uint16_t)mode;
	out->stx_ino = ino;
	out->stx_size = (uint64_t)size;
	out->stx_blocks = (uint64_t)blocks;
	out->stx_atime.tv_sec = atime_s;
	out->stx_atime.tv_nsec = (uint32_t)atime_ns;
	out->stx_mtime.tv_sec = mtime_s;
	out->stx_mtime.tv_nsec = (uint32_t)mtime_ns;
	out->stx_ctime.tv_sec = ctime_s;
	out->stx_ctime.tv_nsec = (uint32_t)ctime_ns;
	out->stx_btime.tv_sec = mtime_s;
	out->stx_btime.tv_nsec = (uint32_t)mtime_ns;
	(void)dev;
}

/* ---------------- 统计输出 ---------------- */

static void dump_stats(void) {
	if (!getenv("DSH_SHIFT_STATS")) {
		return;
	}
	/* fork 子进程里绝不进入 Go：runtime 在 fork 之后不可用。 */
	if (g_forked_child) {
		return;
	}
	char buf[512];
	if (g_enabled <= 0 || !g_go_ready) {
		int n = snprintf(buf, sizeof(buf), "[dsh-wsl-shift] hook inactive (go_ready=%d enabled=%d)\n",
		                 g_go_ready, g_enabled);
		if (n > 0) {
			(void)!syscall(SYS_write, 2, buf, (size_t)n);
		}
		return;
	}
	if (dsh_stats(buf, sizeof(buf))) {
		(void)!syscall(SYS_write, 2, "[dsh-wsl-shift] ", 15);
		(void)!syscall(SYS_write, 2, buf, strlen(buf));
		(void)!syscall(SYS_write, 2, "\n", 1);
	}
}

/*
 * 构造函数：这是初始化 Go 侧最安全的点。
 *
 * 动态加载器会在构造函数阶段之前调用其它库的构造函数，那些构造函数可能调用
 * open/stat 等被我们 interpose 的函数；那时 Go runtime 尚未初始化，调用任何
 * //export 函数都会永久阻塞。因此：
 *   - 构造函数之前：g_go_ready=0，所有 interposer 直接回落真实 libc；
 *   - 构造函数里：主动调用一次 dsh_enabled()，把 Go runtime 拉起来；
 *   - 构造函数之后：g_go_ready=1，正式启用拦截。
 */
__attribute__((constructor)) static void dsh_ctor(void) {
	ensure_symbols();
	pthread_atfork(NULL, NULL, atfork_child);
	atexit(dump_stats);
	int enabled = dsh_enabled();
	g_enabled = enabled ? 1 : 0;
	if (g_enabled && !dsh_shadow_root(g_shadow_root, sizeof(g_shadow_root))) {
		g_shadow_root[0] = 0;
	}
	g_go_ready = 1;
	raw_mark(g_enabled ? "[dsh-c] hook enabled" : "[dsh-c] hook disabled");
}