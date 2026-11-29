# 限制与取舍

本文回答三个问题：**什么情况下不加速、什么情况下会更快但不对、以及为什么不选 FUSE/9P。**

## 1. 硬性限制（不可绕过）

### 1.1 静态链接程序

Go（默认 `CGO_ENABLED=0`）、Rust musl、部分 BusyBox 等静态二进制**直接发 syscall**，
完全绕过 `LD_PRELOAD`，因此：

- 它们访问 `/mnt/<drive>/*` 仍然走 9P，性能与今天一致（**不会更慢，也不会更错**）；
- 它们看到的是真实文件内容（不是影子目录里的 0 字节占位），因为影子目录只是本插件
  给 `readdir` 用的物化目录，路径上不暴露给普通程序。

典型受害者：`go build` / `go test`（Go 工具链）、`docker`、`kubectl`、`terraform`、
`rustup`/cargo 的部分 musl 产物。它们仍然正确工作，只是不享受元数据加速。

### 1.1.1 走裸 syscall 的“动态”程序（阶段二实测的主要缺口）

不是所有动态链接程序都会调用 libc 包装函数。以下两类实测**不会被 `LD_PRELOAD` 接管**：

| 程序 | 现象（5000 文件仓库） | 原因 |
|---|---|---|
| `rg`（ripgrep 15.1） | 1.5x（`grep -rl` 同数据 43x） | 其 walker 的大量路径直接发 syscall；`--stats` 显示 1.43s 总时长里只有 0.018s 在搜索，其余在自身的多线程遍历框架 |
| `ls`（uutils coreutils 0.8） | ~1.0x（GNU `ls` 同数据 94.6x） | `listxattr` 走裸 syscall，`ls -l` 每文件两次 9P xattr 查询 |

判断方法：`DSH_SHIFT_STATS=1 <命令>`。如果 `hits+chit` 远小于程序的文件操作数，
说明它绕开了拦截层。**拦截不到的调用一律仍然正确**，只是回到 9P 速度。

规避建议：需要极限性能时用 GNU 对应实现（本机已装 `gnu-coreutils`：`gnuls`/`gnustat`；
`grep`/`find`/`du` 本身就是 GNU 版），或接受现状——10~90x 的收益已经覆盖日常主力命令。

### 1.1.2 inotify 的保真度（阶段三）

`inotify_add_watch` 在 `/mnt/<盘>` 上已经可用，但事件由「远端 watcher + 影子目录」合成，
不是内核直接盯着 9P 目录，因此有以下边界：

| 项 | 现状 |
|---|---|
| 事件类型 | `IN_CREATE` `IN_DELETE` `IN_MODIFY` `IN_ATTRIB` `IN_MOVED_FROM` `IN_MOVED_TO` `IN_ISDIR` 都会发；`IN_CLOSE_WRITE` `IN_OPEN` `IN_ACCESS`（纯本地行为）由内核对影子文件产生，不会跟随远端 |
| 延迟 | 毫秒级（SSE 往返 + 100ms 去抖），不是微秒级 |
| 断线 | Server 重启/端口变化会断开 SSE，自动退避重连（200ms→5s）；断线期间的远端变更会丢，只影响“通知”，不影响读到正确内容 |
| 监视范围 | 只覆盖 `/mnt/<盘>` 下的路径；影子目录本身在 ext4 上，不占 9P |
| 递归 | `inotify` 本身不递归；本插件对**目录**订阅会带子树（同 inotify 语义：只报该目录直接子项） |

### 1.1.3 目录清单不能推断“不存在”

从旧清单推断某文件不存在会让 `gcc -o out` 之后立刻 `ls out` 报 ENOENT（文件其实存在）。
现在只信服务端明确返回的 ENOENT，清单只用于填充“存在”的条目。详见 `architecture.md` §5.3。

### 1.1.4 符号链接

- **创建**：`ln -s` 走 `/rpc/symlink`，服务端写成 **WSL 兼容的 `IO_REPARSE_TAG_LX_SYMLINK`**
  reparse point（不用 `CreateSymbolicLink`：那需要特权，且相对路径语义与 POSIX 不一致）。
  一次 RPC，创建后立刻出现在目录清单里，不再有 TTL 滞后。
  已验证纯 9P 视角（不加 `LD_PRELOAD`）看到的就是 `l` 类型、`readlink` 与 `cat` 都正常。
- **读**：`lstat` 报 `S_IFLNK`、`ls -l` 显示 `-> 目标`、`find -type l` 正确、`readlink`/`realpath` 正确。
- **打开**：链接仍直通 9P（服务端按 Windows 语义跟随链接，与 POSIX 有细微差别，
  而 9P 能正确解析 LX reparse point），因此通过链接读文件比普通文件慢。
- 仍有边界：`link()`（硬链接）没有 RPC 化，走 9P。

### 1.2 `io_uring`

`io_uring` 的内核提交路径不经过 libc，完全不受 hook 影响。目前常见工具链（git、rust、node）
尚未默认使用；未来若普及，需要单独处理。

### 1.3 setuid 程序

`ld.so` 在 `AT_SECURE` 下会清除 `LD_PRELOAD`，setuid 程序永远不受 hook 影响。非目标。

### 1.4 容器内进程

`docker/podman` 容器内的进程不会继承宿主的 `LD_PRELOAD`，也不会继承本插件的 hook。
在容器里访问 `/mnt/<drive>` 仍然是 9P。非目标。

### 1.5 内核级 IO

loop 设备、块设备直读、`open_by_handle_at`、`/proc/<pid>/root` 等路径不受 hook 影响。

### 1.6 WSL 必须是 mirrored 网络 + `hostAddressLoopback`

Server 只绑 `127.0.0.1`（见 `AGENTS.md` 安全底线），所以 WSL 内的 `127.0.0.1` 必须指向
**Windows 宿主**，这只有 mirrored 网络能做到：

```ini
# %USERPROFILE%\.wslconfig
[wsl2]
networkingMode=mirrored

[experimental]
hostAddressLoopback=true
```

改完必须 `wsl.exe --shutdown` 再启动才生效（`ip addr` 里 `lo` 出现 `10.255.255.254/32`、
并且没有 `eth0` 就是 mirrored）。

NAT 模式下 WSL 的 `127.0.0.1` 是它自己，Server 完全不可达：
`DSH_SHIFT_STATS=1` 会看到 `rpc>0` 但 `rpcok=0`，`/wsl-shift doctor` 报 `hook.active=false`，
`hook.stderr` 里带 `stat: cannot stat ... ` 或连接超时。此时**命令仍然正确**，
只是全部退回 9P 慢路径（回落规则见 §2.8）。

## 2. 本方案主动选择的限制

### 2.1 大文件直通（> 4 MB 默认阈值）

小文件在 `open` 时**全量物化**进 memfd，因此 `mmap` 读到的内容一定正确、重复读必然命中；
大文件则直接返回真实 `/mnt` fd，走 9P。

原因：如果对大文件做懒加载 + 局部填充，`mmap` 会读到“已分配但未填充”的 0 页，
导致 `rg`/`grep`/`git` 等使用 `mmap` 的工具**静默读到空内容**——这是数据正确性事故，
不是性能问题。宁可大文件慢，也不允许静默读错。

阈值可配置（`smallFileThresholdBytes`）。调大可以覆盖更多中等文件，代价是内存与首次下载时间。

### 2.2 不驱逐已打开的 fd

进程级 memfd 上限（默认 512 MB）耗尽时，**新**的 `open` 降级为直通，而不是驱逐已打开的文件。
原因：fd 已经交给程序，无法收回其本地内容；强行驱逐只能让该 fd 的后续读回到远端，
语义上更乱、实现上更危险。

### 2.3 跨进程元数据滞后

- Server 缓存 TTL 500 ms，进程内缓存 TTL 250 ms。
- 同一进程内的写操作立即失效相关路径；跨进程最多滞后 250 ms。
- 因此“A 进程写完立刻在 B 进程 `ls -l` 看时间戳”可能短暂看到旧值，重试即正确。

### 2.4 `ino` 为合成值

Windows 没有 POSIX inode。`st_ino` 用 `FNV-1a(小写全路径)` 合成：

- 同一个路径稳定、跨进程一致；
- **硬链接不共享 ino**；`find -samefile` 等依赖 ino 的工具会退化；
- 在同一个目录内重建同名文件会得到相同 ino（与 POSIX 不同）。

### 2.5 未覆盖的元数据操作

`chmod` / `chown` / `utimensat` / `link` / `symlink` / xattr / `statfs` 默认透传 9P
（慢但正确）。阶段三再按需接管；Windows 与 POSIX 语义差异太大，不强行映射。

### 2.6 每次 bash 调用的固定成本

每次工具调用都要起一次 `wsl.exe`（实测 159–229 ms）与一次登录 shell。
这与 9P 无关，是“命令在 WSL 内执行”的固有成本。不要用它跑几十次短命令；
一次调用里串起多条命令更划算。

### 2.7 c-shared 特有限制

- **宿主进程本身是 Go 二进制**（cgo 动态链接）时，加载本 hook 会出现两个 Go runtime；
  垫片检测到 Go build-id 后**整体退化为不 hook**（慢但稳定）。
- **fork 后未 exec** 的子进程会退化为不 hook（Go runtime 不支持 fork 后继续跑 Go）。
- 每个被 hook 的进程首次加载多 5–15 ms，并常驻 Go runtime（共享页为主）。
- 影子目录、`.so`、配置都在 `~/.dsh-wsl-shift`，卸载只需删该目录。

### 2.8 Server 连不上时一律回落（宁可慢，不可错）

「连不上 Server」包括：Server 没起、端口变了、token 错、WSL 网络不是 mirrored（§1.6）、
Server 正在重启。判定方式是 hook 内部的哨兵 `ErrnoTransport`（`proto.Errno=1000`，
**永远不会作为 errno 交给应用**）。

规则：**任何 interposer 遇到 `ErrnoTransport` 都必须「未处理」（返回 0），交回真实 libc 走 9P。**

| 层 | 行为 |
|---|---|
| `open` / `opendir` / `access` / `mkdir` / `rmdir` / `unlink` / `rename` / `truncate` / `symlink` | RPC 返回传输错误 → 返回“未处理”，libc 继续走 9P |
| `stat` / `statx` / `lstat` | 同上（曾经这里把 1000 直接当 errno 返回，导致 Server 一断 `stat` 就报 `Unknown error 1000`、整条命令失败；现在已统一回落） |
| 缓存/影子层 | 传输失败只影响“这次能否加速”，不写入缓存、不物化半成品，所以下一次调用会重新尝试 RPC |

由此得到的性质：**加速层失效等于“性能退回今天”，绝不等价于“读到空内容/写丢数据/stat 失败”。**
排查时看 `DSH_SHIFT_STATS=1`：`rpc>0` 且 `rpcok=0` 就是“在发 RPC 但全部失败”的特征；
`/wsl-shift doctor` 的 `hook.active` 为 `false` 时，同一份 `hook.stderr` 会带上原因。

## 3. 与其它方案的取舍

| 维度 | 9P 直连（现状） | FUSE 用户态文件系统 | 本方案（LD_PRELOAD + HTTP） |
|---|---|---|---|
| 元数据延迟 | ~1–1.5 ms/次 | 内核 FUSE 往返 + 用户态处理，通常 0.2–1 ms | 冷 0.2–0.4 ms，热 5–20 µs |
| 数据读写 | 走 9P | 走 FUSE，零拷贝难 | 小文件本地 memfd；大文件仍 9P |
| 依赖 | 系统自带 | 需要 libfuse/fusermount/**管理员权限/驱动** | 只需 gcc 编一个 `.so`，无内核模块 |
| 覆盖范围 | 全部进程 | 全部进程（含静态程序） | 只覆盖动态链接 libc 的进程 |
| 正确性风险 | 低 | 中（语义映射、缓存一致性全要自己扛） | 中（但失败即回落，不会更错） |
| 部署成本 | 0 | 高 | 低（插件自动推 `.so` 进 WSL） |
| 崩溃隔离 | 内核 | 用户态 daemon，崩了挂载点死 | 进程内库，崩了只影响该进程；失败回落 |
| 是否被允许 | — | **任务书明令禁止** | ✅ |

选本方案的根本原因：**任务书禁止 FUSE，而 9P 的痛点是元数据**。
用 `LD_PRELOAD` 把元数据“改道”到本机 TCP 直连，可以用极低的部署成本拿走大部分收益，
并且失败时能透明退回 9P——这是 FUSE 做不到的“零风险降级”。

## 4. 已知正确性边界

| 场景 | 行为 |
|---|---|
| 程序改了文件后立刻用另一进程读 | 最多 250 ms 陈旧 |
| Windows 侧程序删了文件，WSL 缓存仍命中 | 最多 250 ms 后 404；可用 `/wsl-shift restart` 强刷 |
| 硬链接 / ino 比较 | 不保证语义 |
| Windows 大小写不敏感 vs Linux 大小写敏感 | 用错误大小写访问已存在文件时，readdir 不会列出它；`open`/`stat` 仍可成功（NTFS 语义） |
| 超长路径 | Server 用 `\\?\` 前缀支持，但超过 32767 字符不支持 |
| 文件名含控制字符 | 协议用长度前缀传输，支持；但个别工具自身不支持 |
| 同一文件被 WSL 与 Windows 同时写 | 最后写入者胜；与今天的 9P 行为一致 |
| Server 崩溃时正在写 | `fsync` 返回 EIO 并告警；`close` 尽力刷盘，可能丢最后一次写 |
| Server 没起 / WSL 连不上 Server（非 mirrored） | 全部 interposer 返回“未处理”，走真实 9P：**慢但正确**，不会 stat 失败、不会读到空内容（§2.8） |

## 5. 不支持但可预期报错的场景

- WSL 发行版不存在 / 未安装 → 插件降级，不挂 bash，保留 pwsh，doctor 给出原因。
- WSL 网络不是 mirrored（缺 `.wslconfig`）→ 插件仍 ready，但 `hook.active=false`、命令退回 9P 速度；
  doctor 的 `hook.stderr` 与日志都会点名这一点（§1.6）。
- WSL 内缺 `gcc` → 构建脚本报错并给出 `apt install gcc` 指引（运行期不依赖 gcc）。
- 会话权限不是 `danger-full-access` → `wsl.exe` 可能无法启动，插件明确报错，不静默降级。
- 盘符不在白名单 → Server 返回 404，hook 回落到真实 9P（该盘不加速，但能用）。