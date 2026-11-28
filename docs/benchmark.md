# 基准测试

> 所有数字都在本机（Windows 11 / WSL2 Ubuntu-26.04 / D: 盘上 5000 文件）实测，
> 使用 `scripts/bench.sh` 与临时 C 探针；**同一命令的“直连”与“hook”两组，各跑多轮取代表值**。
> 9P 的延迟受系统负载影响很大，请以相对倍数与量级为准，不要迷信单次绝对值。

## 测试环境

| 项 | 值 |
|---|---|
| 宿主 | Windows 11，D: 盘（NTFS） |
| WSL | Ubuntu-26.04，内核 6.18，镜像网络 |
| 数据 | `.bench2`：50 个目录 × 100 个 13 字节文件 = 5000 文件 |
| hook | `LD_PRELOAD=~/.dsh-wsl-shift/lib/libdshhook.so`，Server 在本机回环 |
| 工具 | GNU findutils / coreutils（部分 coreutils 是 uutils Rust 版，见下） |

## 结果

| 操作 | 直连 9P | 本插件 | 倍数 | 说明 |
|---|---|---|---|---|
| `find -type f -printf '%s\n'`（5000 文件，逐条 stat） | 3061 ms | 107 ms | **28.6x** | 元数据主路径：1 次 readdir + 5000 次本地缓存命中 |
| `find` 同上（另一轮） | 3268 ms | 244 ms | **13.4x** | 同一命令的抖动区间 |
| `opendir + statx(每项)`（C 探针，C:\Windows\System32 4704 项） | 2909 ms | 43.8 ms | **66x** | 最能代表 hook 本身的能力 |
| `find`（C:\Windows\System32，4704 项） | 2970 ms | 50 ms | **59x** | 同上，GNU find |
| `git status --porcelain`（刚提交的干净仓库） | 1805 ms | 1709 ms | ~1.0x | git 用 LFS 符号 + 自身逻辑，当前不加速（见“已知不达标”） |
| `grep -rl needle`（5000 文件，全部命中） | 7813 ms | 7554 ms | ~1.0x | 内容是逐文件 open+read，收益有限；匹配数 5000 已核对 |
| `ls -lR`（uutils Rust 版 coreutils） | 8180 ms | 8698 ms | ~0.94x | uutils 大量走 raw syscall，绕过 LD_PRELOAD（见下） |
| `cat` 单个 2.7KB 文件 | 4 ms | 10 ms | 慢 2.5x | 进程启动 + 首次连接开销；适合批量命令而非单次小操作 |

## 怎么读这些数字

1. **收益来源是“元数据批量 + 缓存”**：一次 `readdir` 把整个目录的名字/大小/时间/inode 全拿回来，
   之后的逐个 `stat` 全部命中本地内存。`find -printf`、`ls -l`、`du`、LSP 索引这类工具直接受益。
2. **内容读取不是强项**：`grep -r` 每个文件都要 open+read，2 次 RPC 与 9P 的 open+read 成本相当，
   所以基本持平。小文件（≤4MB）会被整块搬进 memfd，重复读才明显变快。
3. **绕过 hook 的程序不受益**：
   - uutils（Rust 版 coreutils，本机 `/usr/bin/stat`、`/usr/bin/ls` 指向它）大量使用 raw syscall；
   - Go 工具链、musl 静态二进制；
   - 这些程序仍然走 9P，性能与今天一致（正确但慢）。
4. **git 目前不达标**：`git status` 的 index refresh 走 `lstat64`/`stat64` 符号。
   我们曾经拦截这组 LFS 别名，实测反而把 git 拖慢约 5x（原因未查清，疑似与 git 的多线程
   preload-index 和 cgo 回调交互有关），因此**本轮先不拦截 LFS 别名**，git 保持 9P 行为。
   这是阶段二要专门解决的点（批量 stat RPC 或 LFS 快路径），不假装达标。

## 复现

```bash
# 1. 起 Server（Windows）
pwsh -File scripts/build.ps1
# 2. 让 WSL 侧拿到 endpoint/token（插件启用后会自动写 ~/.dsh-wsl-shift/config.json）
# 3. 跑基准
bash scripts/bench.sh /mnt/d/<你的 5k 文件仓库>
```

`scripts/bench.sh` 会输出 markdown 表格；`scripts/verify-hook.sh` 用来确认拦截是否生效
（`hits=` 计数 + 耗时对比，装了 strace 时附 syscall 证据）。

## 内存与开销

| 项 | 实测/估算 |
|---|---|
| `libdshhook.so` 大小 | ~7 MB（`-s -w` 后） |
| 每个被 hook 进程的额外 RSS | 主要为 Go runtime 共享页，约 10–20 MB（页共享） |
| 每个进程首次 `dlopen` 初始化 | 5–15 ms |
| 影子目录占位文件 | 每个被列出的文件 1 个 0 字节占位；5000 文件约 50 ms 建完 |
| 小文件 memfd | 默认 ≤4MB 整块物化；单进程上限 512MB，超限后新开文件走直通 |

## 已知不达标项（不粉饰）

- `git status` / 依赖 LFS stat 符号的程序：当前 ~1.0x，且已知错误的加速尝试会变慢。
- uutils 系 coreutils（本机默认 `ls`/`stat`）：raw syscall，无法拦截。
- 大文件（>4MB）与 `mmap`：为保证正确性选择直通 9P。
- `grep -r` 这类内容密集型遍历：~1.0x。

阶段二的路线：批量 stat RPC（一次请求拿多个路径）、LFS 符号的专用快路径、以及
把“目录清单派生 stat”扩展到 `lstat64` 调用方。