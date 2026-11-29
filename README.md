# dsh-wsl-shift

DeepSeek Harness 插件：**把会话工作区的文件操作通过本机 Go 服务搬进 WSL**，
让 Agent 的命令行工具链在 WSL 内跑，同时绕开 WSL2 访问 `/mnt/<drive>` 的 9P/drvfs 慢路径。

Windows GUI 继续用（编辑器、资源管理器、dsh 的 read/write/edit/glob/grep 都是宿主原生 NTFS），
Linux 工具链在 WSL 里爽（git / rg / find / gcc / gopls / node …），两端看的是同一份文件。

- 结构：`dsh-wsl-shift-server.exe`（Go，Windows）+ `libdshhook.so`（薄 C 垫片 + Go c-shared 核心，WSL）
  + `plugin/`（dsh 插件：bash 工具重定向、生命周期、诊断）
- 无 FUSE、无 sshfs、无 9p 用户态、无第三方 hook 框架，全部自研
- 失败一律透明回落到真实 9P：最坏等于今天，不会读错写坏

## 快速开始

```powershell
# 1. 构建（会自动把 Go 装进 WSL 用户目录，并用 gcc 编 .so）
#    Windows 默认执行策略禁止跑脚本，加 -ExecutionPolicy Bypass；
#    没装 PowerShell 7 时把 pwsh 换成 powershell.exe
pwsh -ExecutionPolicy Bypass -File scripts/build.ps1

# 2. 端到端验收（起 Server → 推 .so 进 WSL → 全部断言）
pwsh -ExecutionPolicy Bypass -File scripts/e2e.ps1

# 3. 在 Web GUI 的 Plugins → Add plugin 里填：<本仓库>\plugin
```

## 文档

| 文档 | 内容 |
|---|---|
| [插件说明](plugin/README.md) | 安装、配置、诊断、禁用、限制摘要 |
| [架构设计](docs/architecture.md) | 三端架构、数据流、hook 覆盖矩阵、fd 状态机、影子目录时序 |
| [限制与取舍](docs/limitations.md) | 静态二进制/容器/setuid/大文件/ino 等，以及 vs FUSE vs 9P |
| [基准测试](docs/benchmark.md) | 实测数字、方法、已知不达标项 |

## 现状（阶段一～五）

- ✅ Server：stat / readdir / open / read / write / close / mkdir / rmdir / unlink / rename / truncate / access / symlink，
  多盘路由、token 鉴权、TTL 缓存、句柄回收、结构化日志
- ✅ Hook：open 家族、stat 家族、opendir、命名空间变更、access、fsync、dup、xattr、
  `readlink`/`realpath`、`inotify_add_watch`，含启动期/fork/重入守卫与失败回落
- ✅ 影子目录：opendir 物化 + 目录清单派生 stat 缓存 + 增量刷新
- ✅ 插件：每 Agent 的 WSL bash 工具、隐藏 pwsh、提示段、`/wsl-shift` 命令、doctor 路由
- ✅ 远端变更 → SSE → 原生 inotify；`ln -s` 走 RPC 写 WSL 原生 reparse point
- ✅ e2e 全绿（写读、目录、截断、大文件、UTF-8、遍历、符号链接、inotify）
- ✅ 实测（5000 文件）：`ls -lR` 87x、`grep -rl` 43x、`find` 35x、`du` 29x、`rg -l` 6.9x，见 [基准测试](docs/benchmark.md)
- ⚠️ 静态二进制、uutils `ls` 的裸 syscall xattr、`io_uring`、容器内进程不加速，见 [限制与取舍](docs/limitations.md)

## 开发

```powershell
go build ./...          # Windows 侧
go test ./...           # 单元测试
gofmt -l .              # 格式检查
node --check plugin/index.js
```

WSL 侧构建由 `scripts/build.ps1` 在 WSL 内完成（`-buildmode=c-shared`），源码在 `cmd/hook/`。