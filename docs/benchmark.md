# 基准测试

> 所有数字都在本机实测（Windows 11 / WSL2 Ubuntu-26.04 / D: 盘 NTFS 上的 5000 文件仓库），
> 由 `scripts/bench.sh` 生成：**每个用例先预热一次，再各跑 3 轮取中位数**。
> 9P 延迟受系统负载影响很大，请以倍数与量级为准，不要迷信单次绝对值。

## 测试环境

| 项 | 值 |
|---|---|
| 宿主 | Windows 11，D: 盘（NTFS） |
| WSL | Ubuntu-26.04，镜像网络；22 vCPU，`/dev/shm` 7.8 GB |
| 数据 | `.bench3`：50 个目录 × 100 个 13 字节文件 = 5000 文件（`scripts/mkbench.sh`） |
| hook | `LD_PRELOAD=~/.dsh-wsl-shift/lib/libdshhook.so`，Server 在本机回环 `127.0.0.1` |
| 工具 | GNU findutils / coreutils / grep；`ls` 用 **gnuls**（GNU 9.7）；`rg` 15.1.0 |

## 阶段二结果

| 操作 | 直连 9P (ms) | 本插件 (ms) | 加速比 |
|---|---|---|---|
| `ls -lR`（GNU coreutils） | 6607 | 70 | **94.4x** |
| `find -type f -printf '%s\n'`（逐条 stat） | 3298 | 78 | **42.3x** |
| `du -s` | 3805 | 114 | **33.4x** |
| `grep -rl needle --include=*.txt`（5000 文件全命中） | 7244 | 230 | **31.5x** |
| `rg -l needle --glob '*.txt'` | 2643 | 375 | **7.0x** |
| `git status --porcelain`（热缓存仓库） | 233 | 94 | **2.5x** |

关于后两行要如实说明：

- `rg` 从 1.7x 提到 7.0x，靠的是接管 **`realpath`/`__realpath_chk`**。glibc 的 `realpath`
  会对每一层目录做 `readlink`（**libc 内部调用，`LD_PRELOAD` 拦不到**），9P 上 500µs/次；
  rg 对每个文件调一次，5000 文件就是 2.5s。现在快路径只做词法规范化 + 一次 stat：387µs → 4.7µs。
- `git status` 的倍数**强烈依赖 9P 元数据是否在宿主页缓存里**：同一个仓库，冷一点是
  1836→243ms（7.7x），刚跑完几轮热身时是 233→94ms（2.5x）——因为直连也被缓存加速了。
  插件侧的收益来自“5000 次 stat 变成 50 次 readdir + 本地命中”，这个绝对值（~90ms）是稳定的。

> 阶段三把「用目录清单推断不存在」的负查找删掉了（它会让 `gcc -o` 之后立刻 `ls` 报 ENOENT）。
> 这是**故意**用性能换正确性，详见 `architecture.md` §5.3。

同一份数据在本地 ext4（`/dev/shm`）上的参考值：`ls -lR` 30 ms、`find` 20 ms、`rg -l` 16 ms、
`git status` 33 ms。也就是说元数据类操作已经进入「比本地慢 2~4 倍」的区间，而不是 9P 的 100~300 倍。

## 阶段一结果（保留作对照）

| 操作 | 直连 9P | 本插件 | 倍数 |
|---|---|---|---|
| `find -printf`（5000 文件） | 3061 ms | 107 ms | 28.6x |
| `opendir + statx`（C 探针，C:\Windows\System32 4704 项） | 2909 ms | 43.8 ms | 66x |
| `git status` | 1805 ms | 1709 ms | ~1.0x（当时未接管 LFS stat 符号） |
| `grep -rl` | 7813 ms | 7554 ms | ~1.0x（当时没有内容预取） |
| `ls -lR`（uutils） | 8180 ms | 8698 ms | ~0.94x |

## 阶段二做了什么（对应上表的提升）

1. **接管 LFS 元数据符号**：`stat64/lstat64/fstat64/fstatat64/__xstat64/__lxstat64/__fxstat64/__fxstatat64`。
   带 `_FILE_OFFSET_BITS=64` 编译的程序（git、coreutils）引用的正是这些符号；
   不接管时 hook 对最常见的元数据调用完全“看不见”，`git status` 只有 1.0x。
2. **接管 `readlink`/`readlinkat`**：先查 stat 缓存，非符号链接直接 `EINVAL`，
   不再为每个文件付一次 9P 往返（GNU `ls -l` 每文件问两次）。
3. **负查找**：父目录清单已在缓存里且不含该名字时，直接 `ENOENT`。
   rg/ripgrep 对每个目录都要探测 `.gitignore/.ignore/.rgignore/.jj/.git`，
   5000 文件的仓库里这曾是 250+ 次 RPC。
4. **目录清单 + 小文件内容一次拉回**（`/rpc/listwithdata`，二进制帧）：
   逐文件 open/read 的 2~3 次 RPC 被压成「每个目录 1 次」。
5. **服务端内容缓存**（按 size+mtime 校验，TTL 10s）：重复 grep 时整条链路不碰 NTFS。
6. **按需同步预取**：只读打开某目录里第一个文件时，一次性拉回该目录的小文件内容；
   纯元数据工具（`git status`/`ls`/`find`）从不预取内容，代价为零。
7. **影子目录增量物化**：记录每个影子目录已建好的条目，刷新时只处理新增/类型变化的名字，
   不再每次刷新都对 5000 个名字做一次 `lstat`。

## 符号链接

`ln -s` 现在是一次 RPC（阶段五）：`DSH_SHIFT_STATS=1 ln -s real.txt link.txt` 会看到
`symlink=1/2ms`，创建后立刻出现在目录清单里。此前走 9P，约 1.3ms 且目录可见性滞后一个 TTL。

## 已知不达标

| 项 | 现状 | 原因 |
|---|---|---|
| `rg -l`（Rust） | 7.0x | rg 的 `--stats` 显示 `0.018s 搜索 / 1.43s 总时长`：时间几乎全在它的多线程 walker 里，而这些路径大量走裸 syscall（futex/epoll/nanosleep 占其系统调用时间 90%+），不经过 libc 包装，`LD_PRELOAD` 无从接管。同等工作量用 libc 的 C 探针实测 22~43 µs/文件（22~50x），`grep -rl` 43x 可作佐证。 |
| `ls -lR`（uutils） | ~1.0x | uutils 的 `listxattr` 走裸 syscall，`ls -l` 每文件两次 9P xattr 查询。同一命令换成 GNU `ls` 就是 94.6x。建议装 `gnu-coreutils`（本机已有 `gnuls`）。 |
| Go 静态二进制 | 1.0x | 静态链接不经过动态符号解析，`LD_PRELOAD` 天然无效。 |
| `cat` 单个小文件 | 慢 2.5x | 进程启动 + 首次 TCP 连接开销；插件适合批量命令而非单次小操作。 |

## 怎么读这些数字

- **30~90x 的区间**来自“把 N 次 9P 往返换成 1 次 RPC + 本地缓存命中”，N 越大收益越大；
  目录越大、文件越多越明显。
- **9.9x 的 `git status`** 是有上限的：它必须把 5000 个文件的 stat 全走一遍，
  即使全部命中缓存也要 ~5000 次 cgo 调用，再加上 200+ 次 RPC 的往返（RPC 中位延迟 0.35~0.8 ms）。
- **1.5x 的 `rg`** 不代表 hook 慢：同一棵树上，逐文件 open+read+close 的 C 探针是 22 µs/文件
  （直连 401 ~ 1139 µs/文件），`grep -rl` 是 43x。差的这部分全在 rg 自己不可拦截的路径里。
- 结果会随目录规模、缓存命中率、并发情况波动；`docs/limitations.md` 里有取舍说明。

## 复现

```bash
bash scripts/mkbench.sh          # 生成 5000 文件基准仓库（.bench3）
bash scripts/bench.sh            # 出上表（中位数，已预热）
DSH_SHIFT_STATS=1 <任意命令>     # 看 hook 计数：hits/misses/rpc/rpc_ms/chit/cmiss + 各 RPC 明细
```
