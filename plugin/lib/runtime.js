import { spawn } from 'node:child_process'
import { createWriteStream, existsSync, readFileSync, rmSync, statSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { randomUUID } from 'node:crypto'

import { ensureStateDir, loadConfig, stateDir } from './config.js'
import { detectDistro, runWsl, shQuote } from './wsl.js'

const here = dirname(fileURLToPath(import.meta.url))
const pluginDir = join(here, '..')
export const distDir = join(pluginDir, 'dist')
/** 兼容两种构建产物位置：plugin/dist（打包安装）与仓库根的 dist（本地开发）。 */
const distCandidates = [distDir, join(pluginDir, '..', 'dist')]

const SERVER_EXE = 'dsh-wsl-shift-server.exe'
const HOOK_SO = 'libdshhook.so'

/** 返回第一个存在的文件路径。 */
function firstExisting(paths) {
  for (const p of paths) {
    if (existsSync(p)) return p
  }
  return undefined
}

/** 运行期错误：消息直接展示给用户。 */
export class RuntimeError extends Error {}

/**
 * 管理三端生命周期：Windows HTTP Server、WSL 侧 .so/配置、自检。
 *
 * 一次 DSH profile 只起一个 Server；`ready` 为 true 时才允许给 Agent 挂 bash 工具。
 */
export class ShiftRuntime {
  constructor(logger, options = {}) {
    this.logger = logger
    this.options = options
    this.config = loadConfig()
    this.ready = false
    this.error = undefined
    this.server = undefined
    this.state = undefined
    this.distro = undefined
    this.token = undefined
    this.selfCheck = undefined
    this.starting = undefined
    this.stopping = false
  }

  get endpoint() {
    if (this.state === undefined) return undefined
    return `http://127.0.0.1:${this.state.port}`
  }

  get wslExe() {
    return this.config.wslExe
  }

  /** 启动（幂等）。 */
  async start() {
    if (this.ready) return this
    if (this.starting !== undefined) return this.starting
    this.starting = this.#startInternal()
      .catch((error) => {
        this.error = error instanceof Error ? error.message : String(error)
        this.logger?.warn?.(`dsh-wsl-shift: 启动失败：${this.error}`)
        throw error
      })
      .finally(() => {
        this.starting = undefined
      })
    return this.starting
  }

  async #startInternal() {
    if (process.platform !== 'win32') {
      throw new RuntimeError('dsh-wsl-shift 只支持 Windows 宿主')
    }
    const serverExe = firstExisting(distCandidates.map((dir) => join(dir, SERVER_EXE)))
    const hookSo = firstExisting(distCandidates.map((dir) => join(dir, HOOK_SO)))
    if (serverExe === undefined) {
      throw new RuntimeError(`找不到 ${SERVER_EXE}（已尝试 ${distCandidates.join(', ')}），请先运行 scripts/build.ps1 构建`)
    }
    if (hookSo === undefined) {
      throw new RuntimeError(`找不到 ${HOOK_SO}（已尝试 ${distCandidates.join(', ')}），请先运行 scripts/build.ps1 构建`)
    }

    this.distro = this.config.distro || await detectDistro({ wslExe: this.wslExe })
    if (this.distro === undefined || this.distro.length === 0) {
      throw new RuntimeError('没有检测到 WSL 发行版，请先安装 WSL 或配置 distro')
    }

    this.token = randomUUID().replace(/-/g, '')
    ensureStateDir()
    const stateFile = join(stateDir(), 'server.json')
    rmSync(stateFile, { force: true })

    await this.#spawnServer(serverExe, stateFile, hookSo)
    this.state = await this.#waitState(stateFile, this.config.startupTimeoutMs)
    this.logger?.info?.(`dsh-wsl-shift: server 就绪 ${this.endpoint}（pid ${this.state.pid}）`)

    await this.#installIntoWsl(hookSo)
    this.selfCheck = await this.#selfCheck()
    this.ready = true
    return this
  }

  async #spawnServer(serverExe, stateFile, hookSo) {
    void hookSo
    const args = [
      '--listen', '127.0.0.1:0',
      '--token', this.token,
      '--state-file', stateFile,
      '--cache-ttl', `${this.config.cacheTtlMs}ms`,
      '--log-level', 'info',
    ]
    if (Array.isArray(this.config.drives) && this.config.drives.length > 0) {
      args.push('--drives', this.config.drives.join(','))
    }
    const logPath = join(stateDir(), 'server.log')
    const logStream = createWriteStream(logPath, { flags: 'a' })
    const child = spawn(serverExe, args, {
      windowsHide: true,
      stdio: ['ignore', 'pipe', 'pipe'],
    })
    child.stdout.on('data', (chunk) => logStream.write(chunk))
    child.stderr.on('data', (chunk) => logStream.write(chunk))
    child.on('exit', (code, signal) => {
      logStream.end()
      if (!this.stopping) {
        this.ready = false
        this.error = `server 退出：code=${code} signal=${signal}`
        this.logger?.warn?.(`dsh-wsl-shift: ${this.error}`)
      }
    })
    this.server = child
  }

  async #waitState(stateFile, timeoutMs) {
    const deadline = Date.now() + timeoutMs
    for (;;) {
      if (existsSync(stateFile)) {
        try {
          const parsed = JSON.parse(readFileSync(stateFile, 'utf8'))
          if (typeof parsed.port === 'number' && parsed.port > 0) return parsed
        } catch {
          // 文件可能还在写，继续等。
        }
      }
      if (this.server?.exitCode != null) {
        throw new RuntimeError(`server 启动即退出（code=${this.server.exitCode}），详见 ${join(stateDir(), 'server.log')}`)
      }
      if (Date.now() > deadline) {
        throw new RuntimeError(`等待 server 端口回传超时（${timeoutMs}ms）`)
      }
      await new Promise((resolve) => setTimeout(resolve, 100))
    }
  }

  async #installIntoWsl(hookSo) {
    const so = readFileSync(hookSo)
    const install = await runWsl({
      wslExe: this.wslExe,
      distro: this.distro,
      timeoutMs: 30000,
      input: so,
      script: [
        'set -e',
        'umask 077',
        'mkdir -p "$HOME/.dsh-wsl-shift/lib"',
        'cat > "$HOME/.dsh-wsl-shift/lib/libdshhook.so"',
        'chmod 700 "$HOME/.dsh-wsl-shift/lib/libdshhook.so"',
        'ls -l "$HOME/.dsh-wsl-shift/lib/libdshhook.so"',
      ].join('\n'),
    })
    if (install.code !== 0 || install.timedOut) {
      throw new RuntimeError(`把 libdshhook.so 安装进 WSL 失败：${install.stderr.trim() || `exit=${install.code}`}`)
    }

    const cfg = JSON.stringify({ endpoint: this.endpoint, token: this.token, version: 1 }, null, 2)
    const writeCfg = await runWsl({
      wslExe: this.wslExe,
      distro: this.distro,
      timeoutMs: 15000,
      input: cfg,
      script: [
        'set -e',
        'umask 077',
        'mkdir -p "$HOME/.dsh-wsl-shift"',
        'cat > "$HOME/.dsh-wsl-shift/config.json"',
        'chmod 600 "$HOME/.dsh-wsl-shift/config.json"',
      ].join('\n'),
    })
    if (writeCfg.code !== 0 || writeCfg.timedOut) {
      throw new RuntimeError(`写入 WSL 侧配置失败：${writeCfg.stderr.trim() || `exit=${writeCfg.code}`}`)
    }
  }

  /** 自检：确认 hook 在 WSL 内真的生效（有 hits 计数）。 */
  async #selfCheck() {
    const drive = this.state?.drives?.[0] ?? 'C'
    const probe = `/mnt/${String(drive).toLowerCase()}`
    const script = [
      'export LD_PRELOAD="$HOME/.dsh-wsl-shift/lib/libdshhook.so"',
      `export DSH_SHIFT_ENDPOINT=${shQuote(this.endpoint)}`,
      `export DSH_SHIFT_TOKEN=${shQuote(this.token)}`,
      `DSH_SHIFT_STATS=1 stat -c '%F' ${shQuote(probe)} 1>/dev/null`,
    ].join('\n')
    const result = await runWsl({ wslExe: this.wslExe, distro: this.distro, script, timeoutMs: 20000 })
    // 只有「真的加速过」才算 active：hits（缓存命中）或 rpcok（成功的 RPC）为正。
    // 旧实现用 /hits=\d+/ 判断，hits=0 也算命中，于是 hook 完全连不上 Server 时也报 active。
    const count = (name) => {
      const m = new RegExp(`${name}=(\\d+)`).exec(result.stderr)
      return m === null ? 0 : Number(m[1])
    }
    const hits = count('hits')
    const rpcok = count('rpcok')
    const active = hits + rpcok > 0
    if (!active) {
      this.logger?.warn?.(
        `dsh-wsl-shift: 自检未看到加速生效（hits=${hits} rpcok=${rpcok}），本次只走 9P 慢路径。`
        + '最常见原因是 WSL 连不上 Windows 侧 Server：需要 mirrored 网络 + hostAddressLoopback=true'
        + `（%USERPROFILE%\\.wslconfig）。自检输出：${result.stderr.trim()}`,
      )
    }
    return { active, hits, rpcok, probe, stderr: result.stderr.trim(), code: result.code }
  }

  /** 每个 Agent 的 bash 工具使用的环境前缀。 */
  preamble() {
    const lines = [
      'export LD_PRELOAD="$HOME/.dsh-wsl-shift/lib/libdshhook.so"',
      `export DSH_SHIFT_ENDPOINT=${shQuote(this.endpoint ?? '')}`,
      `export DSH_SHIFT_TOKEN=${shQuote(this.token ?? '')}`,
    ]
    if (this.config.tmpfsEnv !== false) {
      lines.push(
        'export GOCACHE=/dev/shm/dsh-gocache',
        'export TMPDIR=/dev/shm/dsh-tmp GOTMPDIR=/dev/shm/dsh-tmp',
        'export CARGO_TARGET_DIR=/dev/shm/dsh-cargo',
        'mkdir -p "$GOCACHE" "$TMPDIR" "$CARGO_TARGET_DIR" 2>/dev/null || true',
      )
    }
    return `${lines.join('\n')}\n`
  }

  /** HTTP 健康检查。 */
  async health() {
    if (this.endpoint === undefined) return undefined
    try {
      const response = await fetch(`${this.endpoint}/health`, {
        headers: { 'X-DSH-Token': this.token },
        signal: AbortSignal.timeout(3000),
      })
      if (!response.ok) return { ok: false, status: response.status }
      return await response.json()
    } catch (error) {
      return { ok: false, error: error instanceof Error ? error.message : String(error) }
    }
  }

  /** 诊断信息。 */
  async doctor() {
    const health = await this.health()
    return {
      ready: this.ready,
      error: this.error,
      distro: this.distro,
      endpoint: this.endpoint,
      pid: this.state?.pid,
      drives: this.state?.drives,
      config: this.config,
      hook: this.selfCheck,
      health,
      log: join(stateDir(), 'server.log'),
    }
  }

  /** 停止（幂等）。 */
  async stop() {
    this.stopping = true
    this.ready = false
    const child = this.server
    this.server = undefined
    if (child !== undefined && child.exitCode == null) {
      await new Promise((resolve) => {
        const timer = setTimeout(() => {
          try {
            child.kill('SIGKILL')
          } catch {
            // 已经退出。
          }
          resolve()
        }, 3000)
        child.once('exit', () => {
          clearTimeout(timer)
          resolve()
        })
        try {
          child.kill('SIGTERM')
        } catch {
          clearTimeout(timer)
          resolve()
        }
      })
    }
    rmSync(join(stateDir(), 'server.json'), { force: true })
    this.state = undefined
    this.stopping = false
  }
}