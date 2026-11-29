import { spawn } from 'node:child_process'
import { existsSync } from 'node:fs'

/** 默认 wsl.exe 路径。 */
export const DEFAULT_WSL = 'C:\\Windows\\System32\\wsl.exe'

/** 把 Windows 绝对路径转成 WSL 内的 /mnt/<drive>/... 路径。 */
export function windowsToPosix(p) {
  const m = /^([A-Za-z]):[\\/](.*)$/.exec(p)
  if (m === null) {
    throw new Error(`不是 Windows 盘符路径，无法映射进 WSL：${p}`)
  }
  const rest = m[2].replace(/\\/g, '/').replace(/\/+$/, '')
  return rest.length === 0 ? `/mnt/${m[1].toLowerCase()}` : `/mnt/${m[1].toLowerCase()}/${rest}`
}

/** 把 WSL 的 /mnt/<drive>/... 路径转回 Windows 盘符路径。 */
export function posixToWindows(p) {
  const m = /^\/mnt\/([A-Za-z])(?:\/(.*))?$/.exec(p)
  if (m === null) {
    throw new Error(`不是 /mnt/<drive>/... 形式的路径，无法映射回 Windows：${p}`)
  }
  const rest = (m[2] ?? '').replace(/\//g, '\\')
  return rest.length === 0 ? `${m[1].toUpperCase()}:\\` : `${m[1].toUpperCase()}:\\${rest}`
}

/** 单引号 shell 转义。 */
export function shQuote(s) {
  return `'${String(s).replace(/'/g, `'\\''`)}'`
}

/**
 * 在 WSL 内执行一段 bash 脚本。
 *
 * @param {object} options
 * @param {string} [options.wslExe]
 * @param {string} options.distro
 * @param {string} options.script
 * @param {Buffer|string} [options.input] 写入 stdin 的内容
 * @param {number} [options.timeoutMs]
 * @param {NodeJS.ProcessEnv} [options.env]
 * @returns {Promise<{code:number|null, stdout:string, stderr:string, timedOut:boolean}>}
 */
export function runWsl({ wslExe = DEFAULT_WSL, distro, script, input, timeoutMs = 30000, env }) {
  return new Promise((resolve, reject) => {
    const args = ['-d', distro, '--', '/bin/bash', '-lc', script]
    const child = spawn(wslExe, args, {
      windowsHide: true,
      stdio: ['pipe', 'pipe', 'pipe'],
      env: { ...process.env, WSL_UTF8: '1', ...env },
    })
    const out = []
    const err = []
    let timedOut = false
    const timer = timeoutMs > 0
      ? setTimeout(() => {
        timedOut = true
        child.kill()
      }, timeoutMs)
      : undefined
    child.stdout.on('data', (chunk) => out.push(chunk))
    child.stderr.on('data', (chunk) => err.push(chunk))
    child.on('error', (error) => {
      if (timer !== undefined) clearTimeout(timer)
      reject(error)
    })
    child.on('close', (code) => {
      if (timer !== undefined) clearTimeout(timer)
      resolve({
        code,
        stdout: Buffer.concat(out).toString('utf8'),
        stderr: Buffer.concat(err).toString('utf8'),
        timedOut,
      })
    })
    if (input !== undefined) {
      child.stdin.end(input)
    } else {
      child.stdin.end()
    }
  })
}

/** wslExe 是不是一个路径（而不是交给 PATH 解析的裸命令名）。 */
function isPathLike(exe) {
  return /[\\/]/.test(exe) || /^[A-Za-z]:/.test(exe)
}

/** 列出已安装的 WSL 发行版（默认发行版排在第一位）。 */
export async function listDistros({ wslExe = DEFAULT_WSL } = {}) {
  // 只有明确写成路径时才做存在性检查。默认配置里的 'wsl.exe' 是裸命令名，
  // 由 CreateProcess 按 PATH 解析；对它调用 existsSync 会按进程 cwd 解析成
  // <cwd>\wsl.exe，恒为 false —— 那会让 detectDistro() 永远拿不到发行版，
  // 插件于是卡在 ready=false（联动方就不会显示 WSL 选项）。
  if (isPathLike(wslExe) && !existsSync(wslExe)) return []
  try {
    const result = await runWsl({
      wslExe,
      distro: '',
      script: 'true',
      timeoutMs: 5000,
    })
    void result
  } catch {
    // 出错就退回下面的直接调用。
  }
  /**
   * 跑一次 `wsl.exe -l -q`。
   * 只用 stdout：发行版名在 stdout，代理之类的告警在 stderr。
   */
  const query = (exe) => new Promise((resolve, reject) => {
    const child = spawn(exe, ['-l', '-q'], { windowsHide: true, stdio: ['ignore', 'pipe', 'pipe'] })
    const out = []
    child.stdout.on('data', (c) => out.push(c))
    // stderr 必须消费掉，否则某些 wsl.exe 在缓冲写满后阻塞。
    child.stderr.on('data', () => {})
    child.on('error', reject)
    child.on('close', () => {
      const text = Buffer.concat(out).toString('utf8')
      const names = text
        .split(/\r?\n/)
        .map((line) => line.replace(/\0/g, '').trim())
        .filter((line) => line.length > 0 && !line.startsWith('wsl:'))
      resolve(names)
    })
  })

  try {
    return await query(wslExe)
  } catch (error) {
    // PATH 里没有 wsl.exe 时退回 System32 的绝对路径（别直接当成「没装 WSL」）。
    if (error?.code === 'ENOENT' && wslExe !== DEFAULT_WSL && existsSync(DEFAULT_WSL)) {
      try {
        return await query(DEFAULT_WSL)
      } catch {
        return []
      }
    }
    return []
  }
}

/** 检测默认发行版。 */
export async function detectDistro({ wslExe = DEFAULT_WSL } = {}) {
  const names = await listDistros({ wslExe })
  return names.length > 0 ? names[0] : undefined
}