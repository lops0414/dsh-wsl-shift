# dsh-wsl-shift 架构设计

> 状态：阶段一设计定稿（实现中）。
> 关键词：WSL2、LD_PRELOAD、Go c-shared、memfd、影子目录、无 FUSE、全自研。

## 0. 一句话

把 dsh 会话的 Windows 工作区（任意盘符 `C:`/`D:`/`E:`…）通过 **Go HTTP 中间层 + WSL 侧
自研 LD_PRELOAD 拦截层**“语义搬进” WSL：Agent 的命令行工具全部在 WSL 内执行，所有对
`/mnt/<drive>/*` 的 libc 文件调用被改写成“本机 Unix 进程 → TCP → Windows 进程”的直连读写，
从而绕开 WSL2 访问 Windows 盘的 9P/drvfs 慢路径。

**不使用 FUSE、libfuse、go-fuse、sshfs、9p 用户态、dokan、winfsp，也不使用任何第三方 hook 框架。**

## 1. 目标与非目标

### 目标

1. Agent 的 bash 工具调用在 WSL 目标发行版内执行，`cwd` 指向 `/mnt/<letter>/<relpath>`。
2. 这些命令产生的所有 `/mnt/<drive>/*` libc 文件调用由拦截层接管，字节最终由 Windows 侧读盘，
   元数据与内容都不再经过 9P。
3. 多盘（`C:`/`D:`/`E:`…）统一支持，不假设工作区在 `C:`。
4. WSL 侧构建临时态（`GOCACHE`/`TMPDIR`/`GOTMPDIR`/`CARGO_TARGET_DIR`）指向 `/dev/shm`。
5. 启用/禁用时三端生命周期干净：无残留进程、无悬挂句柄、可重复启用。
6. 文件变化可感知（阶段三）：Windows 侧 `ReadDirectoryChangesW` → SSE → WSL 侧真实 inotify。

### 非目标

- 不做工作区整体搬 tmpfs + 双向同步（一致性与内存风险）。
- 不追求覆盖静态链接程序、`io_uring`、容器内进程、setuid 程序。
- 不做跨发行版多实例并行（一个 profile、一个发行版、一个 Server）。
- 把 `read/write/edit/glob/grep` 工具也搬进 WSL 不是默认行为（见 §11.3）。

## 2. 实测基线（本机，2026-11）

| 项 | 值 |
|---|---|
| Windows 盘符 | `C:`、`D:`（`/mnt/c`、`/mnt/d` 均存在） |
| WSL 发行版 | `Ubuntu-26.04`（默认），另有 `docker-desktop` |
| WSL 内核 / 架构 | 6.18.40.1-microsoft-standard-WSL2 / x86_64 |
| WSL glibc / gcc | 2.43 / 15.2 |
| WSL 资源 | 22 vCPU、15796 MB 内存、`/dev/shm` 7.8 GB |
| 网络模式 | `.wslconfig`：`networkingMode=Mirrored`、`hostAddressLoopback=true` |
| WSL→Windows 回环 | `127.0.0.1:<port>` TCP 实测连通（`/dev/tcp` 验证） |
| `wsl.exe` 单次启动 | 159 / 162 / 169 / 174 / 229 ms |
| 9P 目录样本 | `C:\Windows\System32` 4702 项 |
| 9P 元数据代价（用户实测） | 5000 文件遍历 7.2–7.8 s；原生 Windows helper 53 ms（约 105x） |
| DSH | 0.2.2-rc.1，profile `desktop` |

由实测直接得出三条设计约束：

1. `wsl.exe` 启动成本 160–230 ms ⇒ **绝不能**按文件操作起进程，只能每次 bash 工具调用起一次。
2. WSL→Windows 的 `127.0.0.1` 直连可用 ⇒ Server 绑回环即可，无需 NAT 网关/端口转发。
3. 9P 的痛点在**元数据**，因此缓存与批量元数据是收益核心，大文件顺序读写不是。

## 3. 总体架构

```
┌─ Windows 宿主 (DSH Host, Node) ────────────────────────────────────┐
│ plugin/dsh-wsl-shift（bundle 只插入一个 manager 行）               │
│  · 生命周期：拉起/停止 server.exe、健康检查、doctor、失败降级       │
│  · 每个 Agent：bash 工具（LocalBashExecutor 子类 → wsl.exe）       │
│                + tools.restrict({deny:['pwsh']}) + 系统提示段       │
│  · 文件工具不动：宿主进程原生 NTFS                                 │
└──────────────┬────────────────────────────────────────────────────┘
               │ spawn/kill；state 文件（%TEMP%\dsh-wsl-shift\*.json）
               ▼
┌─ dsh-wsl-shift-server.exe（Go，windows/amd64，仅标准库） ──────────┐
│ 127.0.0.1:<随机端口>，X-DSH-Token，多盘白名单 C:/D:/E:…             │
│ stat / readdir(FindFirstFileEx 批量元数据) / open / read / write /  │
│ close / mkdir / rmdir / unlink / rename / truncate / access /       │
│ symlink / health                                                    │
│ TTL 缓存 + 写失效；句柄表 + 空闲回收；slog 结构化日志               │
│ 阶段三：ReadDirectoryChangesW → SSE /rpc/watch                      │
│ 阶段五：/rpc/symlink 直接写 IO_REPARSE_TAG_LX_SYMLINK               │
└──────────────┬────────────────────────────────────────────────────┘
               │ HTTP over 127.0.0.1（mirrored 网络，实测可达）
               ▼
┌─ WSL2 Ubuntu-26.04 ────────────────────────────────────────────────┐
│ bash -lc "export LD_PRELOAD=~/.dsh-wsl-shift/lib/libdshhook.so; …"  │
│   └─ git / rg / find / ls / gcc / gopls / node …（全部继承 hook）   │
│ libdshhook.so = 薄 C 垫片（dlsym + 前缀判定 + 转发）                │
│               + Go c-shared 核心（HTTP / fd 表 / memfd / 缓存 / 影子）│
│ ~/.dsh-wsl-shift/{lib,shadow,config.json}                          │
│ /dev/shm/dsh-{gocache,tmp,cargo}                                   │
│ 阶段三：进程内订阅 SSE → 改写影子条目 → 原生 inotify                │
└────────────────────────────────────────────────────────────────────┘
```

### 3.1 为什么两侧各做一部分

- **Windows 侧**：GUI、编辑器、`read/write/edit/glob/grep` 工具都跑在宿主进程里，
  直接使用 NTFS，**根本不经过 9P**，已经是全链路最快。
- **WSL 侧**：只有命令行工具链（git/rg/find/ls/编译器/LSP）会被 9P 拖慢，也只把这部分搬过去。
- 两端看的是**同一份 NTFS 文件**，所以既不需要同步、也不会出现“两个副本”。

## 4. 数据流

### 4.1 `ls -l /mnt/d/proj`

```
stat("/mnt/d/proj")            → 1 RPC（缓存后 0 RPC）
opendir("/mnt/d/proj")         → Go 核心：查目录缓存 → miss 则 1 RPC readdir（条目自带元数据）
                                 → 物化 ~/.dsh-wsl-shift/shadow/d/proj/<name>（目录真建，文件 touch 0444）
                                 → 真实 opendir(shadow/d/proj) 返回 DIR*
readdir()                      → 内核读本地目录项，零 RPC
fstatat(dirfd, "a.c")          → dirfd → /proc/self/fd → shadow/d/proj/a.c → 还原 /mnt/d/proj/a.c
                                 → 命中“父目录清单派生”的 stat 缓存，零 RPC
```

### 4.2 `cat a.txt`（≤ 4 MB）

```
open("/mnt/d/proj/a.txt", O_RDONLY) → 1 RPC open + 1 RPC read（全量）
                                    → memfd_create + ftruncate(size) + fchmod + futimens
                                    → 内容写入 memfd → 返回 memfd fd
read / mmap                         → 纯本地内存
close                               → close(memfd)
```

### 4.3 `echo hi > a.txt`

```
open(..., O_CREAT|O_WRONLY|O_TRUNC) → 1 RPC open（Windows 侧立即建出空文件）
write                               → 写 memfd，记脏区
close                               → 脏区合并 → 1 RPC write → 1 RPC close
```

### 4.4 `git status`（5000 文件仓库）

```
每个目录 1 次 opendir → 1 次 readdir RPC，目录内所有 lstat 由该次清单缓存命中
写类操作（.git/index.lock、objects）→ memfd 缓冲 → close 回写
```

## 5. Hook 覆盖矩阵（与实现一致）

阶段：P1=MVP，P2=性能，P3=健壮性。

| libc 函数 | 阶段 | 命中 `/mnt/<L>/*` 时的行为 | 备注 |
|---|---|---|---|
| `open` `open64` `openat` `openat64` `creat` | P1 | 目录 → 影子目录真实 fd；普通文件 → RPC open + memfd（≤4MB）或直通 fd；`O_CREAT/O_TRUNC/O_APPEND/O_EXCL` 在服务端生效后本地重建语义 | `O_CLOEXEC` 透传；`O_TMPFILE`/`O_PATH` 直通 |
| `read` `pread` `write` `pwrite` `readv` `writev` `lseek` `mmap` | **不 hook** | memfd 已整块物化，真实 libc 直接读写/映射即可 | 这是“小文件全量物化”带来的最大简化：读路径零拦截 |
| `close` | P1 | 可写且内容/大小变化时整块回写 + `close` RPC；关闭 memfd | 引用计数处理 `dup` |
| `stat` `stat64` `lstat` `lstat64` `fstatat` `fstatat64` `newfstatat` `__xstat*` `__lxstat*` `__fxstat*` `__fxstatat*` `statx` | P1/P2 | 本进程 stat 缓存（目录清单派生，TTL 10s）→ 负缓存/父目录清单判不存在 → 再退到单条 RPC | 阶段二恢复 LFS 符号拦截：git 只认 `lstat64/stat64`，不接管就完全看不见（见 benchmark 阶段一/二对比） |
| `fstat` `fstat64` | P1 | 表内 fd → 远端元数据；否则真实函数 | 保证 `stat(path)` 与 `fstat(fd)` 一致 |
| `access` `faccessat` `faccessat2` | P1 | RPC stat 后判 R/W/X；只读属性 → `W_OK` 返回 EACCES | |
| `opendir` | P1/P2 | 刷新影子目录（TTL，阶段二起增量物化：只处理新增/变类型的条目）→ 真实 `opendir(shadow)` | **不 hook `readdir/closedir/getdents`** |
| `dup` `dup2` `dup3` `fcntl(F_DUPFD*)` | P1 | 复制 fd 登记、引用计数 | 否则 dup 后关闭会丢回写 |
| `truncate` `truncate64` | P1 | RPC + 缓存失效 | 打开态截断由 memfd + close 回写覆盖 |
| `fsync` `fdatasync` | P1 | 强制回写 + `fsync` RPC | 失败返 EIO |
| `mkdir` `mkdirat` `rmdir` `unlink` `unlinkat` `rename` `renameat` `renameat2` | P1 | RPC + 缓存失效 + 影子同步 | `renameat2` 非 0 标志回落 |
| `getxattr` `lgetxattr` `listxattr` `llistxattr` | P1 | 直接返回 ENOTSUP | Windows 盘无有意义的 POSIX xattr；9P 上每次约 1.4ms，是最贵的元数据调用之一 |
| `readlink` `readlinkat` `__readlink_chk` | P2 | stat 缓存表明不是符号链接 → 立即 `EINVAL`；真链接交真实调用 | GNU `ls -l` 每文件问两次，rg 实测每文件两次；9P 上每次 ~1.7ms |
| `realpath` `__realpath_chk` `canonicalize_file_name` | P2 | 词法规范化 + 一次 stat；不存在 → `ENOENT`；是符号链接或 stat 失败 → 交真实实现 | glibc 的 realpath 会对每层目录做 **libc 内部** `readlink`（`LD_PRELOAD` 拦不到），9P 上 500µs/次。rg 每文件调一次，这是它从 1.7x 提到 7.0x 的原因 |
| `chdir` `fchdir` `getcwd` | 不 hook | 真实 `/mnt` 路径，`pwd` 真实 | 相对路径靠 `getcwd` + `/proc/self/fd` 还原 |
| `symlink` `symlinkat` | P4（已实现） | RPC → 服务端写 `IO_REPARSE_TAG_LX_SYMLINK` reparse point（WSL 原生格式）；失败退 `CreateSymbolicLinkW`，再失败回落真实 `symlink` | 见 §5.2.3 |
| `chmod` `chown` `utimensat` `link` `statfs` | P3 | 透传 9P | 仍走 9P，正确但不加速 |
| `inotify_add_watch` `inotify_rm_watch` | P3（已实现） | watch 挂在影子目录的同名条目上 + 订阅服务端 `/rpc/watch`；远端事件到达时改写影子条目，由内核投递真实 `IN_*` | 详见 §5.2 |
| `openat2` | 不覆盖 | 透传 9P | 用量极低 |
| `io_uring`、直接 `syscall()`、静态链接（Go/musl）、Rust raw syscall（uutils）、容器、setuid | 不可能覆盖 | 仍走真实 `/mnt`（正确，性能同今天） | 见 `docs/limitations.md` |

**启动期与 fork 安全**（实测踩出来的三条硬约束）：

1. **构造顺序**：动态加载器可能在执行本库构造函数之前，让其它库的构造函数调用 `open/stat`。
   此时 Go runtime 尚未初始化，调用 `//export` 函数会永久阻塞在 `_cgo_wait_runtime_init_done`。
   因此构造函数之前 `g_go_ready=0`（全部直通），构造函数里主动拉起 Go runtime 后才置 1。
2. **fork**：Go runtime 不支持 fork 后继续使用。`pthread_atfork` 子进程处理器把整个 hook
   退化为直通（慢但正确）；`fork+exec` 不受影响。
3. **重入**：Go 初始化期间再次进入 libc 包装时，线程局部标志让该次调用直接走真实函数，
   避免 `sync.Once`/配置初始化自锁。

**失败回落**：连接失败、协议错误、超时都映射成内部哨兵 `ErrnoTransport`，调用方一律返回
“未处理”并调用真实 libc。只有服务端明确返回的业务 errno 才抛给程序。
**统一安全网**：任何分发失败（连接失败、2 s 超时、5xx、协议错、内部错误）→ 计 `fallback`
并调用真实函数。宁可慢，不可错。

## 5.1 阶段二缓存层次（按命中顺序）

```
open/stat 调用
   │
   ├─ ① 进程内 stat 缓存（目录清单派生，TTL 10s / 单条 250ms）
   │     └─ 命中：纯内存，零 RPC
   ├─ ② 负缓存 + 父目录清单「不存在判定」
   │     └─ 命中：直接 ENOENT（rg 每目录探测 .gitignore/.ignore/.jj 全靠这条）
   ├─ ③ 目录内容缓存（listwithdata 带回的小文件内容，TTL 10s，上限 64MB）
   │     └─ 只读打开：memfd 本地物化，零 RPC（rg/grep 的主路径）
   └─ ④ 单条 RPC（stat/open/read/close）
```

预取策略：**只在某目录里第一次真正只读打开文件时**，同步拉一次该目录的小文件内容
（`maxfile` 默认 64KB，`budget` 默认 8MB/目录）。纯元数据工具（`git status`/`ls`/`find`）
从不触发预取，因此不为此付出任何代价。

服务端另有一层内容缓存（按 `size+mtime` 校验，TTL 10s）：重复 grep 同一批文件时，
RPC 仍会发出，但不再触碰 NTFS，实测把 `listwithdata` 从 8 ms/目录降到 1 ms/目录。

## 5.2 阶段三：远端变更 → 原生 inotify

目标：让 WSL 里的程序（编辑器、构建监听、`inotifywait`、`chokidar`、`watchman` 客户端）
在 `/mnt/<drive>` 上拿到**真正的 inotify 事件**，而不是轮询。

```
程序 inotify_add_watch(fd, "/mnt/d/proj", mask)
   │
   ├─ C 垫片：resolve 到 /mnt/<盘> → Go 核心 dsh_inotify_add
   │
   ├─ Go：① 确保影子条目存在（目录→物化影子目录，文件→0 字节占位）
   │       ② 在**影子路径**上挂真实 inotify_add_watch（裸 syscall 254）
   │       ③ 向 Server 订阅 GET /rpc/watch?drive=D&path=/proj
   │
Server：每个订阅根一个 ReadDirectoryChangesW（子树 + 全量过滤）
   │      事件 → 失效自己的元数据/内容缓存 → 扇出给所有订阅者（SSE）
   │
   └─ Go：收到 SSE 事件 → 失效本进程缓存 → **改写影子条目**
            add    → 建文件/建目录
            modify → 写 1 字节再截断（内核发 IN_MODIFY）
            remove → 删条目（IN_DELETE）
            rename → rename_old 暂存 + rename_new 时对影子做真实 rename
                     （内核因此发出 IN_MOVED_FROM / IN_MOVED_TO，而不是删+建）
   → 内核把事件投递给程序，事件名与真实文件名一致
```

要点与取舍：

- **不注入内核事件**：我们没有（也不允许）FUSE，所以走“影子条目 + 真实 watch”这条路，
  程序看到的是内核发出的真事件，`IN_ISDIR`、事件名、`wd` 语义都正确。
- **去抖 100ms**：Windows 一次写常常连发 modify/rename 多条，去抖后程序不会被事件风暴刷屏。
- **rename 配对**：`ReadDirectoryChangesW` 没有 cookie，只能按“300ms 内出现 rename_new”配对，
  配对成功就做真实 rename（得到 MOVED_FROM/TO），否则 400ms 后按删除处理。
- **断线重连**：SSE 断开（Server 重启、端口/token 变化）后按 200ms→5s 退避重连；
  断线期间远端变更会丢，程序只是“没收到通知”（与不装插件时轮询语义一致），不会读到错数据。
- **成本**：只有调用 `inotify_add_watch` 的进程才会建 SSE 连接；普通命令零开销。

## 5.2.1 符号链接（reparse point）

WSL 在 NTFS 上把 symlink 存成 **`IO_REPARSE_TAG_LX_SYMLINK` reparse point**，
Go 的 `os.FileInfo` 不会把它识别成 `ModeSymlink`（实测 `Lstat` 报普通文件、大小 0）。
后果是 `ls -l` 少一个 `l`、`find -type l` 命中 0、`realpath` 返回链接自身。

现在三处一起修：

1. **stat**：`FileAttributes & FILE_ATTRIBUTE_REPARSE_POINT != 0` ⇒ `S_IFLNK`；
2. **目录项**：`ModeFromAttrs` 同样把 reparse point 报成链接，`find -type l` 正确；
3. **影子目录**：链接条目物化成**悬空符号链接**（只为让 `readdir` 的 `d_type=DT_LNK` 正确），
   影子条目的“种类”（文件/目录/链接）一起参与增量刷新判断。

**打开链接一律直通 9P**：Windows 侧打不开 WSL 的 LX reparse point（会 EIO），
而 9P 本身能正确解析，所以 `cat link` 走慢路径但结果正确。

**创建**符号链接在阶段五改为走 `/rpc/symlink`（见 5.2.3），创建后立刻出现在目录清单里；
打开链接仍一律直通 9P。

## 5.2.2 两个会咬人的 Windows 细节

- **句柄必须带 `FILE_SHARE_DELETE`**。Go 的 `os.OpenFile` 只给 `FILE_SHARE_READ|WRITE`，
  于是服务端还持着句柄时，别的进程对这个文件 `unlink`/`rename` 就失败：
  实测 `git init` / `git commit` 在 `.git/HEAD.lock` 上报 “Device or resource busy”。
  现在服务端统一用自写的 `openFileShared`（`CreateFile` + DELETE 共享位）。
- **只读关闭不能失效缓存**。早期版本在 `close` 和 `open` 之后无条件 `invalidateStat`，
  连只读打开都会把内容缓存和目录清单删掉，于是同一文件第二次 `open` 要走
  `readdir+open+read+close` 四条 RPC（实测 1640µs/次）。现在只有写过的对象才失效：
  `lstat` 0.9µs、`open+close` 4.8µs、`open+read+close` 5.1µs。
- **兜底**：若服务端把空闲句柄回收了（崩溃/长时间未用），写回失败时会按路径重开一次再写，
  保证数据落盘而不是丢掉。

## 5.2.3 创建符号链接（`/rpc/symlink`）

POSIX 的 `ln -s` 在 WSL 侧走我们的 RPC，服务端不调用 `CreateSymbolicLinkW`，而是直接写
**`IO_REPARSE_TAG_LX_SYMLINK`** 重解析点：

```
REPARSE_DATA_BUFFER {
  ULONG  ReparseTag        = 0xA000001D
  USHORT ReparseDataLength = 4 + len(target)
  USHORT Reserved          = 0
  ULONG  Version           = 2
  UCHAR  Target[]          = UTF-8 目标（相对/绝对原样保存）
}
```

为什么是这个格式：

- `CreateSymbolicLinkW` 需要 `SeCreateSymbolicLinkPrivilege`（管理员/开发者模式），普通用户直接失败；
- 它创建的是 Windows 符号链接，相对目标按 Windows 语义解析，且 9P 会把它当“宿主符号链接”；
- 而 LX reparse point 是 **WSL 自己用的格式**：不需要特权，相对目标是相对链接所在目录，
  9P 读出来就是标准 POSIX 符号链接。实测不加 `LD_PRELOAD` 的纯 9P 视角能看到
  `l` 类型、正确目标、正确长度。

失败时依次退 `CreateSymbolicLinkW` → 真实 `symlink(2)`（9P），保证最坏情况不比今天差。

## 5.3 一条必须记住的正确性教训

阶段二为了省 RPC，曾用“父目录清单里没有这个名字 ⇒ 返回 ENOENT”做负查找。
这在基准里很漂亮（rg 少 250 次 RPC），但**是错的**：清单可能比磁盘旧，
而 gcc/ld 生成输出文件的最后一步可能走我们拦不到的路径（`O_TMPFILE`/`linkat`），
于是 `gcc -o out ... && ls out` 会报 “No such file or directory”——文件明明在。

现在的规则：

- 只有**服务端明确回 ENOENT** 的权威结论才进负缓存（TTL 250ms）；
- 目录清单只用于“填充已知存在的条目”，绝不用于否定存在性；
- 服务端目录清单缓存 TTL 降到 50ms（`cacheTtlMs`），hook 侧清单派生缓存 TTL 2s。

代价是 git status 从 9.9x 降到 ~7.7x、rg 少几个点；这条代价必须付。

## 6. fd 映射状态机

```
                 open 命中 /mnt/<L>/*
                         │
               RPC open + stat（失败 → PASSTHROUGH）
                         │
       ┌─────────────────┼──────────────────────────┐
       │ is_dir          │ size ≤ 4 MB              │ size > 4 MB / 超内存上限
       ▼                 ▼                          ▼
  [DIRPASS]        [MATERIALIZED]                [PASSTHROUGH]
  真实 shadow 目录  memfd(size, mode, mtime)      真实 /mnt fd
  记 remote_path    内容已全量写入                不进 fd 表
       │                 │
       │                 │ write / pwrite / ftruncate
       │                 ▼
       │             [DIRTY] ──fsync──► flush 脏区(RPC) ──► [MATERIALIZED]
       │                 │
       │                 └──close──► flush 脏区(RPC) → close(RPC)
       │                              → close(memfd) ──► [CLOSED]
       ▼
  closedir / close ──► [CLOSED]

  任何阶段 RPC 失败 → fallback 计数；已打开 fd 继续用 memfd 本地数据
  fork：父进程 atfork 前刷脏；子进程（未 exec）整体退化为“不 hook”，直接调真实 libc
  单进程 memfd 累计 > 512 MB → 新 open 一律 PASSTHROUGH（不驱逐已打开 fd）
  进程退出：atexit 尽力刷脏（尽力而为，不保证）
```

关键取舍：**不驱逐已打开的 fd**。fd 一旦交给程序，就无法收回其本地内容；
因此容量上限只影响“新开的文件”，而不是把已开文件的内存抢走。

## 7. 影子目录与 readdir 时序

```
hook(ls/git/find)        libdshhook.so(Go 核心)        shadow tree          Server
    │ opendir("/mnt/d/p") │                                │                  │
    ├────────────────────►│ 1. 目录缓存 TTL 250 ms           │                  │
    │                     │ 2. miss → RPC readdir ───────────────────────────────►│
    │                     │◄──── 条目（name/mode/size/mtime 全带）────────────────┤
    │                     │ 3. mkdir shadow/d/p；文件 touch 0444
    │                     │ 4. 写 shadow/d/p/.dsh-meta（P2 跨进程复用）
    │                     │ 5. 清单灌入本进程 stat 缓存
    │                     │ 6. real opendir(shadow) ───────►│                  │
    │◄── DIR*（真实 fd）───┤                                │                  │
    │ readdir()           │ 内核直接读本地目录项（零 RPC）   │                  │
    │ fstatat(dirfd,"a")  │ 7. dirfd → readlink(/proc/self/fd) → /mnt/d/p/a
    │                     │ 8. stat 缓存命中（零 RPC）；miss → RPC 回填
```

规则：

- 影子目录只是**目录项的形状**：目录真实创建，普通文件 0 字节 `0444`
  （即使被误读也只会失败，不会静默返回空内容）。
- 目录 TTL 到期、或发生写操作后，下一次 `opendir` 重新拉取。
- 单目录条目上限 20 万，防止 inode 爆炸。
- 影子根：`~/.dsh-wsl-shift/shadow/<letter>/<path>`，与 `/mnt/<letter>` 一一镜像。
- 进程内缓存 TTL 250 ms，短于 Server 的 500 ms；写操作立即失效本进程相关路径，
  Server 侧同时失效自身缓存。跨进程最多滞后 250 ms。

## 8. 协议（Windows Server）

默认 JSON；Go 核心带 `Accept: application/x-dsh-kv` 时改用 `k=v\n` 行格式 + 表单请求体
（C 侧不解析 JSON，是性能考量，不是能力缺失）。

| 方法 | 路径 | 请求 | 响应 |
|---|---|---|---|
| GET | `/health` | — | 版本、uptime、drives、缓存命中率、句柄数 |
| POST | `/rpc/stat` | `drive,path` | `mode,size,mtime_ns,atime_ns,ctime_ns,ino,is_dir,is_link` |
| POST | `/rpc/readdir` | `drive,path` | `name_len\tmode\tsize\tmtime\tino\tname` 流 |
| POST | `/rpc/listwithdata`（P2） | `drive,path,maxfile,budget` | 二进制帧：清单 + 小文件内容（一次 RPC 覆盖整目录） |
| POST | `/rpc/open` | `drive,path,flags` | `handle_id,size,mode,is_dir` |
| POST | `/rpc/read` | `handle_id,offset,length` | `application/octet-stream` |
| POST | `/rpc/write` | `handle_id,offset` + 原始 body | `written=N` |
| POST | `/rpc/close` `/truncate` `/mkdir` `/rmdir` `/unlink` `/rename` | 同上 | `ok=1` |
| GET | `/rpc/watch`（P3，已实现） | `drive,path`（query） | SSE：`event: change` + `data: op=<add\|remove\|modify\|rename_old\|rename_new> drive=<D> path=</x>`，每 20s 一条 `: ping` |

`/rpc/listwithdata` 的帧格式（小端）：

```
u32 count
repeat count 次：
  u32 nameLen, u32 mode, i64 size, i64 mtimeNs, u64 ino, u32 dataLen
  name[dataLen?]  →  name bytes + data bytes
```

`dataLen == 0` 表示该条目只有元数据（目录、过大、超过 budget、读失败）。
服务端对内容做 (size, mtime) 校验的 TTL 缓存，重复 grep 时不再碰 NTFS。

请求头统一带 `X-DSH-Token`；每个请求记 `req id`、盘符、路径、耗时到 slog。

## 9. WSL 侧实现（`libdshhook.so`）

### 9.1 分工

- **C 垫片**（约 400–500 行）：
  1. `dlsym(RTLD_NEXT, …)` 解析真实函数指针（首次缓存）；
  2. `(dirfd, path)` → 绝对路径：`AT_FDCWD` 用**裸 syscall** `getcwd`；否则通过
     `/proc/self/fd/N` **裸 `readlink`**（避开自身 hook）；命中 shadow 前缀则还原成 `/mnt/<L>`；
  3. 词法规范化后判定 `/mnt/[a-z]/` 前缀；
  4. 命中 → 调 `//export dsh_*`；`errno` 严格保存/恢复；
  5. 守卫：线程局部 `in_hook` 防重入、fork 子进程、宿主为 Go 二进制 → 全部直接走真实函数。
- **Go 核心**（约 2500–3500 行）：HTTP 客户端（连接池）、fd 表、memfd 创建/预读/回写、
  脏区合并、stat 合成、`struct stat`/`struct statx` 填充、影子目录与 `.dsh-meta`、
  两级缓存、统计与 `DSH_SHIFT_DEBUG/STATS`。

**天然无递归**：Go 侧所有文件操作走 raw syscall（Go 运行时不调用 libc），
读配置、写影子目录都不会被自己的 hook 拦截。

### 9.2 两个必须处理的坑

1. **宿主本身是 Go 二进制**：cgo 动态链接的 Go 程序会被 `LD_PRELOAD` 加载，两个 Go runtime
   同进程会崩。垫片 constructor 解析 `/proc/self/exe` 的 ELF notes，发现 `Go` build-id
   → 打印一次告警，所有 interposer 直通 libc，完全不初始化 Go 核心。
2. **fork 未 exec**：Go runtime 不支持 fork 子进程内继续跑 Go。`pthread_atfork` 子进程处理器
   置 `unhooked=1`，子进程全部直通（慢但正确）；`fork+exec` 不受影响。

### 9.3 路径判定

- 绝对路径：必须 `/mnt/<单字母>/`（a–z），`/mnt/wsl`、`/mnt/wslg` 不拦。
- 相对路径：`AT_FDCWD` → `getcwd()` 拼接；其他 dirfd → `/proc/self/fd/N` 还原，
  shadow 前缀映射回 `/mnt/<L>`。
- `..`/`.`：词法折叠；不解析宿主软链（Windows 侧软链极少，阶段二再做）。
- 任何解析失败 → 视为未命中，调真实函数。

## 10. 安全模型

- Server 只监听 `127.0.0.1`（不是 `0.0.0.0`），仅本机可连。
- `X-DSH-Token` 常数时间比较；token 由插件随机生成，经 `0600` 配置文件传入 WSL。
- 盘符白名单（`--drives`），请求必须带 `drive` 且为单字母；`path` 必须以 `/` 开头，
  按段拒绝 `..`，再做 `Clean`；拼成 `\\?\C:\…` 长路径形式。
- 句柄 5 分钟空闲回收，进程退出时全关；Server 退出时清理 state 文件。
- WSL 侧配置文件 `0600`，影子目录只读占位。

## 11. 插件层：怎么把工具搬进 WSL

### 11.1 挂载方式（沿用已验证范式）

不替换宿主 `ctx.shell`（会与 `sessionController` 启动时序冲突，`dsh-bash-env` 已踩过），
而是在**每个 Agent 自己的 ctx** 上：

1. `agent.ctx.isolate('shell')` 隔离域里实例化 `LocalBashExecutor` 子类；
2. `execute()` 改为 `executeArgv(spec, [wsl.exe, '-d', distro, '--', '/bin/bash', '-lc', preamble + command])`；
3. `agent.ctx.tools.register(bashTool)`；
4. `agent.ctx.tools.restrict({ deny: ['pwsh'] })`（disposer 登记到进程级表，防热重载残留死限制）；
5. `agent.ctx.systemPrompt.section(...)` 说明路径与加速边界。

### 11.2 preamble

```bash
export LD_PRELOAD="$HOME/.dsh-wsl-shift/lib/libdshhook.so"
export DSH_SHIFT_ENDPOINT=http://127.0.0.1:<port> DSH_SHIFT_TOKEN=<token>
export GOCACHE=/dev/shm/dsh-gocache TMPDIR=/dev/shm/dsh-tmp GOTMPDIR=/dev/shm/dsh-tmp
export CARGO_TARGET_DIR=/dev/shm/dsh-cargo
cd '<posix cwd>' || exit 1
<command>
```

`LD_PRELOAD` 在 bash 启动**之后**导出：登录 shell 自身的启动文件不做拦截（更快更安全），
所有子进程继承。

### 11.3 文件工具为什么不搬

`read/write/edit/glob/grep` 运行在宿主 Node 进程里，直接读写 NTFS，**从不经过 9P**。
把它们改到 WSL 只会增加每次调用 160 ms 以上的 `wsl.exe` 启动与一跳转发。
提供 `fileToolsInWsl` 开关（默认关闭）留给特殊需求。

### 11.4 降级策略

Server 起不来 / WSL 不可用 / 自检失败 → **不挂 bash、不 restrict pwsh**，只写日志与提示段。
会话永远保留可用终端；下次 `/wsl-shift restart` 可重试。

## 12. 失败模式与回落

| 失败 | 表现 | 处理 |
|---|---|---|
| Server 未启动 / 已崩溃 | 连接拒绝 | 所有 hook 直通真实 9P；命令正常但慢；doctor 显示异常 |
| 请求超时（2 s） | 同上 | 计 fallback，直通 |
| 单个 RPC 5xx | 该操作失败 | 对 stat/readdir 直通；对写操作返回 EIO 并告警 |
| WSL 重启 / 网络抖动 | 连接断开 | 下次请求重连；进程内缓存继续服务已打开文件 |
| 影子目录损坏 | 目录列举异常 | 删除该目录影子后重建 |
| 内存上限 | 新文件变慢 | 新 open 走 PASSTHROUGH |
| 插件被禁用 | — | 撤销注册/限制 → 停 server → 删 state 文件；影子目录保留 |

## 13. 性能模型（预期）

| 场景 | 9P 直连 | 本方案（冷） | 本方案（热） |
|---|---|---|---|
| 单次 stat | ~1–1.5 ms | ~0.2–0.4 ms（TCP+NTFS） | ~5–20 µs（缓存） |
| 目录列举（N 项） | N 次 RPC | 1 次 RPC + N 次本地 touch | 0 RPC |
| 目录内 N 次 lstat | N 次 RPC | 0（清单派生缓存） | 0 |
| 小文件重复读 | 每次 9P | 首次全量下载 | 全本地 memfd，P99 < 100 µs |
| 大文件顺序读 | 9P | 直通 9P | 直通 9P（不变） |

真正的收益来自**元数据密集**场景（git status、find、ls -lR、LSP 索引），
而不是大文件吞吐，这与用户实测结论一致。

## 14. 阶段划分（已完成 1–5）

- **阶段一（MVP）**：Server 全量元数据/IO、Go 核心 hook（矩阵 P1）、影子目录、插件挂载、
  e2e、3x 验收。
- **阶段二（性能）**：LFS 元数据符号、`readlink`/`stat` 缓存、`/rpc/listwithdata` 内容预取、
  服务端内容缓存、影子目录增量刷新、10x 基准报告。
- **阶段三（变更通知）**：`ReadDirectoryChangesW` + SSE + `inotify_add_watch` 重定向 +
  影子条目改写 + 断线重连（进程内实现，无独立 agent 进程）。
- **阶段四（realpath 与正确性修补）**：接管 `realpath`/`canonicalize_file_name`、
  只读关闭不失效缓存、句柄补 `FILE_SHARE_DELETE`、符号链接按 reparse point 正确上报。
- **阶段五（创建符号链接）**：`/rpc/symlink` 直接写 `IO_REPARSE_TAG_LX_SYMLINK`，
  创建即入清单，失败回落 `CreateSymbolicLinkW` → 真实 9P `symlink(2)`。

## 15. 目录结构

```
cmd/dsh-wsl-shift-server/    Windows HTTP Server（//go:build windows）
cmd/hook/                    c-shared：C 垫片 + Go 核心（含 SSE/inotify 桥接）
cmd/hook/csrc/               C 头文件与契约注释
internal/proto|winfs|server|cache|hook/   可单测的核心
plugin/                      dsh 插件层（bundle + manager + bash 工具）
scripts/                     setup-wsl-go / build / e2e / verify-hook / bench
docs/                        architecture / limitations / benchmark
```