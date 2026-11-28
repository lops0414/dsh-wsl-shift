# 变更记录

按阶段记录，每个阶段一次提交；性能数字都来自 `scripts/bench.sh`（5000 文件仓库、预热后取中位数），
口径与局限见 `docs/benchmark.md`。

## 阶段一：可用（MVP）

- Windows 侧 Go HTTP 服务（只绑 `127.0.0.1`、`X-DSH-Token` 鉴权、多盘路由）。
- 自研 hook `libdshhook.so`：薄 C 垫片 + Go `c-shared` 核心；
  `open` 走 RPC 并整块物化进 memfd（≤4MB），`opendir` 物化「影子目录」让 `readdir` 全本地，
  `stat` 用「目录清单一次拉全」填充缓存。
- 失败一律透明回落真实 libc（连接失败/超时/协议错/内部错误 → 走 9P），绝不返回错数据。
- dsh 插件：拉起服务、安装 hook、注册 `bash` 工具（命令经 `wsl.exe` 在 WSL 内执行）。
- 与 `dsh-bash-env` 的联动契约：动态握手（`globalThis.__DSH_WSL_SHIFT__` / `__DSH_BASH_ENV__`），
  `wsl` 成为选择器第三项；联动模式下本插件不注册 `bash`。

## 阶段一修补（三个致命问题）

1. **脚本必须走 stdin**：`wsl.exe` 会把 argv 拼成命令行并再过一层 shell，多行脚本里的双引号被吃掉、
   `$VAR` 被提前展开（`mkdir -p "$GOCACHE"` → `mkdir -p "" "" ""`）。改用 `bash -ls` + stdin。
2. **服务端句柄不能用 `O_APPEND`**：Go 的 `os.File` 在 append 模式禁止 `WriteAt`，
   所有追加写变 EIO，`git commit` 100% 失败。
3. **工具定义要读实时运行态**：插件热重载会换端口/token，长期持有的工具定义必须每次读当前值。

## 阶段二：性能

- 恢复 LFS 元数据符号拦截（`stat64/lstat64/fstatat64/__xstat64/...`）：git 只认这些。
- 接管 `readlink`/`readlinkat`：非链接直接 `EINVAL`（`ls -l` 与 rg 每文件问两次）。
- 负查找 + 负缓存、`/rpc/listwithdata`（一次 RPC 带目录清单 + 小文件内容）、
  服务端内容缓存、按需同步预取、影子目录增量物化。

## 阶段三：变更通知

- 服务端 `ReadDirectoryChangesW` → SSE（`GET /rpc/watch`），每根一条循环、多订阅者共享。
- Hook 拦截 `inotify_add_watch`/`inotify_rm_watch`：watch 挂在影子条目上，
  远端事件到达时改写影子条目，由内核投递真实 `IN_CREATE`/`IN_MODIFY`/`IN_MOVED_FROM`/`IN_MOVED_TO`。
- **正确性教训**：删除「用目录清单推断文件不存在」的负查找——它会让 `gcc -o out` 之后
  `ls out` 报 ENOENT（文件其实存在）。

## 阶段四：realpath 与三个隐蔽缺陷

- 接管 `realpath`/`__realpath_chk`/`canonicalize_file_name`：glibc 的 realpath 会对每层目录做
  **libc 内部** `readlink`（`LD_PRELOAD` 拦不到），9P 上 500µs/次；rg 每文件一次。
  `rg -l` 因此从 1.7x 提到 7.0x。
- 只读关闭不再失效缓存（同一文件第二次 open 从 1640µs 降到 4.8µs）。
- 服务端句柄补 `FILE_SHARE_DELETE`（否则 `git commit` 在 `.git/HEAD.lock` 上报 Device busy）。
- 符号链接按 `IO_REPARSE_TAG_LX_SYMLINK` 正确上报（`ls -l`、`find -type l`、`realpath`）。

## 阶段五：`ln -s` 走 RPC

- 服务端 `/rpc/symlink` 直接写 WSL 原生 reparse point（不需要管理员/开发者模式；
  相对目标按 POSIX 语义解析；9P 与 Windows 两侧都能正确识别）。
- 创建后立刻出现在目录清单里（不再等 TTL）；相对的、绝对的、悬空的链接都正确。

## 实测（5000 文件仓库）

| 操作 | 直连 9P | 本插件 | 加速比 |
|---|---|---|---|
| `ls -lR`（GNU） | 8443 ms | 97 ms | **87x** |
| `grep -rl` | 7609 ms | 176 ms | **43x** |
| `find -printf` | 3189 ms | 92 ms | **35x** |
| `du -s` | 2906 ms | 100 ms | **29x** |
| `rg -l` | 2590 ms | 377 ms | **6.9x** |
| `git status` | 252 ms | 166 ms | 1.5x（热缓存口径；冷一点是 7.7x） |

## 仍不覆盖

Go 静态二进制（`CGO_ENABLED=0`）、uutils `ls` 的裸 syscall xattr、`io_uring`、setuid 程序、
容器内进程：这些不经过 `LD_PRELOAD`，仍然正确、只是不加速。详见 `docs/limitations.md`。
