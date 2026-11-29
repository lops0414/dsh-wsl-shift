# dsh-wsl-shift

DeepSeek Harness 的 Windows 插件：**把会话工作区的文件操作通过本机 Go 服务搬进 WSL**，
让 Agent 的命令行工具链（git / rg / find / ls / gcc / gopls / node …）在 WSL 内运行，
同时绕开 WSL2 访问 `/mnt/<drive>` 的 9P/drvfs 慢路径。

不引入 FUSE、sshfs、9p 用户态、dokan/winfsp，也不用任何第三方 hook 框架。
拦截层是自研的 `libdshhook.so`（薄 C 垫片 + Go c-shared 核心）。

---

## 一、它做了什么

```
Windows 宿主
  dsh 插件（本包）
    - 拉起 / 停止 dsh-wsl-shift-server.exe
    - 把 libdshhook.so 装进 WSL，写 0600 配置
    - 给每个 Agent 注册 bash 工具（命令经 wsl.exe 在 WSL 内执行）
    - 隐藏 pwsh（可关），保证命令统一在 Linux 侧
  dsh-wsl-shift-server.exe（Go）
    - 只监听 127.0.0.1:<随机端口>，X-DSH-Token 鉴权
    - 多盘路由 C:/D:/E:…，stat / readdir / open / read / write / rename …
    - 元数据 TTL 缓存 + 写失效
WSL2
  bash / git / rg / find …
    └─ libdshhook.so（LD_PRELOAD）
         - /mnt/<letter>/* 的 libc 调用改走本机 HTTP
         - 小文件整块进 memfd（连 mmap 都正确）
         - opendir 物化影子目录，readdir 全本地
         - 元数据缓存：目录清单一次拉全，逐个 stat 全命中
         - inotify 桥接：远端 ReadDirectoryChangesW → SSE → 改写影子条目
           → 内核投递真实 IN_CREATE/IN_MODIFY/IN_MOVED_FROM/IN_MOVED_TO
```

关键设计取舍写在仓库的 `docs/architecture.md`，已知限制在 `docs/limitations.md`。

### 实测加速（5000 文件仓库，`scripts/bench.sh`）

| 操作 | 直连 9P | 本插件 | 加速比 |
|---|---|---|---|
| `ls -lR`（GNU） | 5863 ms | 62 ms | **94.6x** |
| `grep -rl` | 6222 ms | 145 ms | **42.9x** |
| `find -printf` | 2653 ms | 70 ms | **37.9x** |
| `du -s` | 2682 ms | 86 ms | **31.2x** |
| `git status` | 1670 ms | 169 ms | **9.9x** |
| `rg -l` | 2297 ms | 1542 ms | 1.5x |

`rg` 和 uutils 版 `ls` 有大量路径直接发裸 syscall，`LD_PRELOAD` 接管不到（详见
`docs/limitations.md` 1.1.1）；`ls` 换成 GNU 版 `gnuls` 即可拿到 94.6x。

## 二、安装

1. 构建产物（需要本机 Go，以及 WSL 里的 gcc；脚本会自动把 Go 装进 WSL 用户目录）：

   ```powershell
   pwsh -ExecutionPolicy Bypass -File scripts/build.ps1
   ```

   （没装 PowerShell 7 时把 `pwsh` 换成 `powershell.exe`；Windows 默认执行策略禁止跑脚本。）

   产出：

   ```
   dist/dsh-wsl-shift-server.exe
   dist/libdshhook.so
   ```

2. 在 Web GUI 的 **Plugins → Add plugin** 填本仓库的 `plugin` 目录绝对路径：

   ```
   D:\contribute\dsh-wsl-shift\plugin
   ```

   或让 Agent 调用 `plugin_manager.install_bundle`，`target` 传该目录。

3. 插件启用后会自己完成：起 Server → 探测 WSL 发行版 → 推 `.so` → 自检。
   成功时新开的会话会出现 `bash` 工具、`pwsh` 被隐藏。

> 需要 DSH >= 0.2.2-rc.1；会话权限建议 `danger-full-access`（受限令牌下 `wsl.exe` 可能起不来）。

## 三、配置

配置文件：`%DSH_HOME%\dsh-wsl-shift\config.json`（首次启用时自动生成）。

| 字段 | 默认 | 说明 |
|---|---|---|
| `distro` | 空（自动取默认发行版） | 目标 WSL 发行版 |
| `wslExe` | `C:\Windows\System32\wsl.exe` | wsl.exe 路径 |
| `drives` | `[]`（自动探测） | 允许访问的盘符白名单 |
| `cacheTtlMs` | 500 | Server 侧元数据缓存 TTL |
| `smallFileThresholdBytes` | 4194304 | 超过此大小直接走 9P（保证 mmap 正确） |
| `memfdCapBytes` | 536870912 | 单进程 memfd 上限 |
| `hidePwsh` | `true` | 是否在会话里隐藏 pwsh |
| `tmpfsEnv` | `true` | 把 GOCACHE/TMPDIR 等指到 /dev/shm |
| `startupTimeoutMs` | 20000 | 启动等待上限 |

## 四、诊断

- 斜杠命令：`/wsl-shift status`、`/wsl-shift doctor`、`/wsl-shift restart`
- HTTP：`GET /plugins/dsh-wsl-shift/doctor`（Server 健康、hook 自检、每个 Agent 的挂载状态）
- 日志：`%DSH_HOME%\dsh-wsl-shift\server.log`
- WSL 内单独验证：

  ```bash
  LIB="$HOME/.dsh-wsl-shift/lib/libdshhook.so"
  LD_PRELOAD="$LIB" DSH_SHIFT_STATS=1 stat -c %s /mnt/d/contribute/dsh-wsl-shift/go.mod
  ```

  出现 `hits=N` 说明拦截生效。

## 五、禁用 / 卸载

- 关闭插件卡片（或 `plugin_manager.set_bundle`）：管理器会撤销工具注册与 `pwsh` 隐藏，
  停掉 Server 并删除端口回传文件；`~/.dsh-wsl-shift` 下的 `.so`、影子目录、配置保留，
  下次启用直接复用。
- 彻底清理：在 WSL 里 `rm -rf ~/.dsh-wsl-shift`，在 Windows 删除 `%DSH_HOME%\dsh-wsl-shift`。

## 六、已知限制（摘要）

- **静态链接程序**（Go 工具链、musl）直接发 syscall，不经过 LD_PRELOAD：仍走 9P，正确但慢。
- **大文件**（>4MB）为 `mmap` 正确性选择直通 9P。
- **setuid 程序**、**容器内进程** 不受影响（LD_PRELOAD 被清除/不继承）。
- 每次 bash 调用固定有 160–230ms 的 `wsl.exe` 启动成本（与 9P 无关）。
- 跨进程元数据最多滞后约 250ms（目录清单派生缓存可到 10s，写操作会立即失效）。
- 宿主本身是 Go 二进制时（cgo 动态链接），hook 会自动退化为不拦截，避免双 runtime。
- fork 后未 exec 的子进程退化为不拦截。

完整说明见 `docs/limitations.md`。
## 七、与 dsh-bash-env 的冲突（重要）

`dsh-bash-env` 同样会接管 `bash` 这个名字：PowerShell 模式下它会把模型发出的 `bash`
调用**透明改写成 `pwsh`**。两个插件同时启用时，本插件的 `bash` 会被它劫持，
命令实际跑在 PowerShell 里。

- 使用本插件时请**禁用 `dsh-bash-env`**（插件卡片关掉即可）；
- 若你只是想临时切回 Git Bash，重新启用它并关掉本插件；
- `hidePwsh: false` 只影响本插件是否隐藏 pwsh，不会解除 dsh-bash-env 的改写。