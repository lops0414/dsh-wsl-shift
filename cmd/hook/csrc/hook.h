/*
 * hook.h —— libdshhook.so 的 C 垫片与 Go 核心之间的契约。
 *
 * 所有 dsh_* 函数由 Go（//export）实现，语义统一：
 *   返回 1 = 已处理：*out_err 为 0 表示成功，否则为 errno；
 *   返回 0 = 未处理：C 垫片必须调用真实 libc。
 *
 * 这些函数不得在构造函数里调用（Go runtime 可能尚未初始化），
 * 只能在一次真实的 libc 调用路径上惰性触发。
 */
#ifndef DSH_WSL_SHIFT_HOOK_H
#define DSH_WSL_SHIFT_HOOK_H

#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#include <stddef.h>
#include <stdint.h>
#include <sys/stat.h>
#include <sys/types.h>

#ifdef __cplusplus
extern "C" {
#endif

int dsh_enabled(void);
int dsh_shadow_root(char *buf, size_t n);

/* 由 Go 的 init() 回调：表示 Go runtime 已就绪，此后 C 垫片才允许进入 Go。 */
void dsh_mark_ready(void);

int dsh_open(const char *path, int flags, uint32_t mode, int *out_fd, int *out_is_dir,
             char *out_shadow, size_t shadow_len, int *out_err);
int dsh_close(int fd, int *out_err);
int dsh_dup(int oldfd, int newfd);
int dsh_fstat(int fd, struct stat *out, int *out_err);
int dsh_stat(const char *path, int follow, struct stat *out, int *out_err);
int dsh_statx(const char *path, int follow, struct statx *out, int *out_err);
int dsh_access(const char *path, int mode, int *out_err);
int dsh_opendir(const char *path, char *out_shadow, size_t shadow_len, int *out_err);
int dsh_mkdir(const char *path, uint32_t mode, int *out_err);
int dsh_rmdir(const char *path, int *out_err);
int dsh_unlink(const char *path, int *out_err);
int dsh_rename(const char *from, const char *to, int *out_err);
int dsh_truncate(const char *path, int64_t size, int *out_err);
int dsh_fsync(int fd, int *out_err);
int dsh_stats(char *buf, size_t n);

/* 由 C 侧实现：把 Go 侧数据填进 struct stat / struct statx，避免 cgo 结构体字段类型问题。 */
void dsh_fill_stat(struct stat *out, unsigned long long ino, unsigned long long dev,
                   unsigned mode, unsigned nlink, unsigned uid, unsigned gid,
                   long long size, long long blocks, long long blksize,
                   long long atime_s, long long atime_ns,
                   long long mtime_s, long long mtime_ns,
                   long long ctime_s, long long ctime_ns);

void dsh_fill_statx(struct statx *out, uint32_t mode, uint64_t ino, uint64_t dev,
                    unsigned nlink, unsigned uid, unsigned gid,
                    long long size, long long blocks,
                    long long atime_s, long long atime_ns,
                    long long mtime_s, long long mtime_ns,
                    long long ctime_s, long long ctime_ns);

#ifdef __cplusplus
}
#endif

#endif /* DSH_WSL_SHIFT_HOOK_H */