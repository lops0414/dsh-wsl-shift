import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { homedir } from 'node:os'
import { dirname, join } from 'node:path'

/** dsh 用户目录。 */
export function dshHome() {
  const fromEnv = process.env.DSH_HOME
  if (typeof fromEnv === 'string' && fromEnv.length > 0) return fromEnv
  return join(homedir(), '.dsh')
}

/** 插件运行期状态目录。 */
export function stateDir() {
  return join(dshHome(), 'dsh-wsl-shift')
}

/** 插件配置文件路径。 */
export function configPath() {
  return join(stateDir(), 'config.json')
}

/** 默认配置。 */
export function defaultConfig() {
  return {
    // 目标发行版；留空自动取默认发行版。
    distro: '',
    // wsl.exe 路径；默认交给 PATH 解析，避免 System32 重定向之类的问题。
    wslExe: 'wsl.exe',
    // 允许访问的盘符；留空自动探测。
    drives: [],
    // 元数据缓存 TTL（毫秒）。
    cacheTtlMs: 500,
    // 小文件整块物化阈值（字节）。
    smallFileThresholdBytes: 4 * 1024 * 1024,
    // 单进程 memfd 上限（字节）。
    memfdCapBytes: 512 * 1024 * 1024,
    // 是否在会话里隐藏 pwsh（默认隐藏，命令统一走 WSL）。
    hidePwsh: true,
    // 是否把构建临时目录指到 /dev/shm。
    tmpfsEnv: true,
    // 健康检查超时（毫秒）。
    startupTimeoutMs: 20000,
  }
}

/** 读取配置：缺省值 + 用户覆盖。 */
export function loadConfig() {
  const base = defaultConfig()
  const file = configPath()
  if (!existsSync(file)) return base
  try {
    // 用户可能用记事本/PowerShell 保存成「UTF-8 with BOM」，先剥掉 BOM 再解析。
    const text = readFileSync(file, 'utf8').replace(/^\uFEFF/, '')
    const parsed = JSON.parse(text)
    const merged = { ...base, ...parsed }
    if (!Array.isArray(merged.drives)) merged.drives = []
    return merged
  } catch {
    return base
  }
}

/** 确保状态目录存在。 */
export function ensureStateDir() {
  const dir = stateDir()
  mkdirSync(dir, { recursive: true })
  return dir
}

/** 写一份默认配置，方便用户发现可调项。 */
export function writeDefaultConfigIfMissing() {
  const file = configPath()
  if (existsSync(file)) return
  mkdirSync(dirname(file), { recursive: true })
  writeFileSync(file, `${JSON.stringify(defaultConfig(), null, 2)}\n`, 'utf8')
}