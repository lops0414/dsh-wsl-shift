# 项目规则（AGENTS.md）

## 回复语言

- 始终使用简体中文回复用户，除非用户明确要求使用其他语言。
- 代码、命令、路径、标识符、错误原文保持原样，不要为了“翻译”而改写。

## 项目性质

`dsh-wsl-shift` 是 DeepSeek Harness 的 Windows 插件：把会话工作区“语义上”搬进 WSL，
让 Agent 的命令行工具链全部在 WSL 内跑，同时避开 WSL2 访问 `/mnt/<drive>` 的 9P/drvfs 慢路径。

## 禁止依赖（违反即失败）

- ❌ FUSE：`libfuse`、`fusermount`、`go-fuse`、任何 FUSE 绑定
- ❌ `sshfs`、`rclone mount`、`dokan`、`winfsp`
- ❌ 任何 9p / nfs / cifs / smb 的用户态实现或封装
- ❌ 任何第三方 LD_PRELOAD / inline hook 框架（libhook、frida、plthook…）
- ❌ 任何第三方网络文件系统 / 分布式存储 / 文件同步 SDK

允许：Go 标准库；C 标准库 + POSIX 系统调用；Linux `memfd_create`/`inotify`/`epoll`；
Windows `ReadDirectoryChangesW`/`GetLogicalDrives`/`CreateFile`/`ReadFile`/`WriteFile`。
Go 侧 `go list -m all` 必须只有主模块（零第三方依赖）。

## 本机事实（勿再猜）

- Windows 11；工作区盘符 `C:`、`D:`；git 无全局 user.name/email（用仓库级配置）。
- WSL 默认发行版 `Ubuntu-26.04`（另有 `docker-desktop`），glibc 2.43，gcc 15.2，x86_64。
- WSL 网络为 **mirrored** + `hostAddressLoopback=true`：WSL 内访问 Windows 的 `127.0.0.1:<port>`
  实测连通，不需要 NAT 网关地址。
- `wsl.exe` 单次启动 160–230ms：**禁止**按文件操作起 `wsl.exe`，只允许每次 bash 工具调用起一次。
- WSL 内 Go 工具链装在 `~/.dsh-wsl-shift/toolchain/go`（免 sudo），由 `scripts/setup-wsl-go.ps1` 维护。
- DSH 版本 0.2.2-rc.1；插件范式参考同机 `D:\contribute\dsh-bash-env`（已验证可用）。

## 工程约定

- Go 1.22+，模块 `github.com/xiaoy/dsh-wsl-shift`；Windows 侧 `//go:build windows`，WSL 侧 `//go:build linux`。
- 共享类型放无 build tag 的 `internal/proto`。
- 构建产物只进 `dist/`（gitignore），`scripts/build.ps1` 一键生成。
- 每个阶段一个独立 commit，信息用中文；不把多个阶段混在一次提交里。
- 性能结论必须有 `scripts/bench.sh` 的实测表格支撑，禁止估算当结论。
- C 层每个 interposer 必须写清契约：入参、命中/未命中、返回语义、errno、回落条件。

## 安全底线

- hook 任何异常（连不上、超时、协议错、内部 panic）都必须透明回落到真实 libc 调用。
- 宁可慢，不可错：不允许出现“静默读到空内容/静默丢写”的路径。
- Server 只绑 `127.0.0.1`，强制 `X-DSH-Token`；路径必须校验盘符白名单与 `..` 逃逸。