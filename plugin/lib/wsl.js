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

/** 列出已安装的 WSL 发行版（默认发行版排在第一位）。 */
export async function listDistros({ wslExe = DEFAULT_WSL } = {}) {
  if (!existsSync(wslExe)) return []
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
  return new Promise((resolve) => {
    const child = spawn(wslExe, ['-l', '-q'], { windowsHide: true, stdio: ['ignore', 'pipe', 'pipe'] })
    const out = []
    child.stdout.on('data', (c) => out.push(c))
    child.on('error', () => resolve([]))
    child.on('close', () => {
      const text = Buffer.concat(out).toString('utf8')
      const names = text
        .split(/\r?\n/)
        .map((line) => line.replace(/\0/g, '').trim())
        .filter((line) => line.length > 0 && !line.startsWith('wsl:'))
      resolve(names)
    })
  })
}

/** 检测默认发行版。 */
export async function detectDistro({ wslExe = DEFAULT_WSL } = {}) {
  const names = await listDistros({ wslExe })
  return names.length > 0 ? names[0] : undefined
}