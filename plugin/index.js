import { createWslBashTool } from './lib/bash-tool.js'
import { ShiftRuntime } from './lib/runtime.js'
import { windowsToPosix } from './lib/wsl.js'
import { writeDefaultConfigIfMissing } from './lib/config.js'

export const name = 'dsh-wsl-shift'
export const inject = ['tools', 'agents', 'systemPrompt']

/** 对外（dsh-bash-env 等联动方）的 API 版本。 */
export const WSL_SHIFT_API = 1

/** 当前进程内启用中的 runtime / 插件 ctx，供联动 API 使用。 */
let activeRuntime
let activeCtx
let reconcileHook = () => {}
const readyWaiters = new Set()

function publishReady() {
  if (typeof globalThis === 'undefined') return
  globalThis.__DSH_WSL_SHIFT__ = {
    api: WSL_SHIFT_API,
    get ready() {
      return activeRuntime?.ready === true
    },
    get distro() {
      return activeRuntime?.distro ?? null
    },
    status: wslShiftStatus,
    createTool: createWslBashToolFor,
    onReady: onWslShiftReady,
  }
  const status = wslShiftStatus()
  for (const waiter of [...readyWaiters]) {
    try {
      waiter(status)
    } catch {
      // 联动方回调异常不影响本插件。
    }
  }
  // ready 变化也要重新对账：dsh-bash-env 可能正等着我们的 ready 来决定是否显示 wsl 选项。
  try {
    reconcileHook(status)
  } catch {
    // ignore
  }
}

/** 给联动方读取的运行时状态。 */
export function wslShiftStatus() {
  return {
    api: WSL_SHIFT_API,
    present: true,
    ready: activeRuntime?.ready === true,
    distro: activeRuntime?.distro ?? null,
    endpoint: activeRuntime?.endpoint ?? null,
    error: activeRuntime?.error ?? null,
  }
}

/** 订阅 ready 变化；已经 ready 时异步回调一次。返回 dispose。 */
export function onWslShiftReady(callback) {
  readyWaiters.add(callback)
  if (activeRuntime?.ready === true) {
    queueMicrotask(() => {
      try {
        callback(wslShiftStatus())
      } catch {
        // ignore
      }
    })
  }
  return () => readyWaiters.delete(callback)
}

/** 需要自己拼 argv 时用：返回 wsl.exe / distro / 环境前缀。 */
export function wslCommandPrefix() {
  if (activeRuntime?.ready !== true) return null
  return {
    wslExe: activeRuntime.wslExe,
    distro: activeRuntime.distro,
    preamble: activeRuntime.preamble(),
  }
}

/**
 * 给联动方的运行时视图：所有字段都在**调用时**读取当前的 activeRuntime。
 *
 * 原因：dsh-bash-env 会长期持有一份我们给的工具定义。如果它闭包捕获的是旧的
 * runtime 对象，本插件热重载/重启（端口、token 都变了）后那份定义就会用过期
 * endpoint 跑，hook 直接失效。有了这个视图，工具定义只在下一次调用时取最新值。
 */
function liveRuntimeView() {
  return {
    get wslExe() {
      return activeRuntime?.wslExe ?? 'wsl.exe'
    },
    get distro() {
      return activeRuntime?.distro
    },
    get config() {
      return activeRuntime?.config ?? {}
    },
    preamble() {
      return activeRuntime?.preamble() ?? ''
    },
  }
}

/**
 * 给联动方（dsh-bash-env）复用：返回一个可直接 tools.register 的 bash 工具定义。
 *
 * @param {object} [options]
 * @param {object} [options.ctx] 注册用的 Context（通常是 agent.ctx.isolate('shell')）
 * @param {object} [options.agent]
 * @param {string} [options.posixCwd] 覆盖会话的 WSL 工作目录
 * @param {Function} [options.Base] 可选，默认现场加载 @deepseek-ai/dsh-bash-local
 * @param {Function} [options.defineTool] 可选，默认现场加载 @deepseek-ai/dsh-tools
 */
export async function createWslBashToolFor({ ctx, agent, posixCwd, Base, defineTool } = {}) {
  if (activeRuntime?.ready !== true) {
    throw new Error('dsh-wsl-shift 尚未就绪（Server 或 WSL 未启动）')
  }
  const hostCtx = ctx ?? activeCtx
  const base = Base ?? await activeCtx.loader
    .import('@deepseek-ai/dsh-bash-local', () => ({}))
    .then((mod) => mod.LocalBashExecutor ?? mod.default)
  const define = defineTool ?? await activeCtx.loader
    .import('@deepseek-ai/dsh-tools', () => ({}))
    .then((mod) => mod.defineTool)
  let cwd = posixCwd
  if (cwd === undefined && agent !== undefined) {
    const workingDirectory = activeCtx.get('workingDirectory')
    const windowsCwd = workingDirectory === undefined ? process.cwd() : await workingDirectory.ensure(agent, undefined)
    cwd = windowsToPosix(windowsCwd)
  }
  return createWslBashTool({
    Base: base,
    defineTool: define,
    ctx: hostCtx,
    runtime: liveRuntimeView(),
    posixCwd: cwd ?? '/mnt/c',
    onWarning: (message) => activeCtx.logger.warn(`dsh-wsl-shift: ${message}`),
  })
}

/** dsh-bash-env 是否在管终端：它接管时我们只提供能力，不抢 bash 这个名字。 */
function bashEnvOwnsTerminal() {
  const handshake = globalThis.__DSH_BASH_ENV__
  return handshake !== undefined && handshake !== null && handshake.active === true
}

/** 给模型的系统提示：说明命令在哪跑、路径怎么写、哪些东西不加速。 */
function toolchainRule(runtime) {
  return [
    `Shell commands in this session run inside WSL${runtime.distro ? ` (${runtime.distro})` : ''}, not on Windows.`,
    'Use the `bash` tool for commands; `pwsh` is intentionally hidden in sessions where this plugin is active.',
    'Inside bash, the workspace is a POSIX path under `/mnt/<drive>/...` (the session cwd is already correct).',
    'The `read`/`write`/`edit`/`glob`/`grep` tools still take Windows paths (`D:\\...`); do not pass `/mnt/...` to them.',
    'File metadata and small-file IO on `/mnt/<drive>/...` are served by a local Windows helper, so ls/find/grep/git are fast;',
    'statically linked binaries (Go, musl) bypass the accelerator and use the normal slow mount.',
    'Build caches are redirected to /dev/shm via GOCACHE/TMPDIR/GOTMPDIR/CARGO_TARGET_DIR.',
  ].join(' ')
}

/**
 * Host 侧插件入口。
 *
 * 只插入一个管理器行：拉起 Windows Server、把 .so 装进 WSL，然后在每个 Agent
 * 自己的 ctx 上注册 bash 工具并隐藏 pwsh。所有注册随 Agent 销毁，
 * 不影响未启用本插件的会话。
 */
export function apply(ctx) {
  writeDefaultConfigIfMissing()
  const runtime = new ShiftRuntime(ctx.logger)
  activeCtx = ctx
  activeRuntime = runtime
  /** @type {Map<object, {installed?: boolean, busy?: boolean, disposers?: Array<() => void>}>} */
  const records = new Map()
  let basePromise
  let defineToolPromise
  let stopped = false

  const warn = (message) => ctx.logger.warn(`dsh-wsl-shift: ${message}`)

  const ensureBase = () => {
    basePromise ??= ctx.loader.import('@deepseek-ai/dsh-bash-local', () => ({})).then((mod) => {
      const Base = mod.LocalBashExecutor ?? mod.default
      if (typeof Base !== 'function') {
        throw new Error('无法加载 @deepseek-ai/dsh-bash-local（需要 DSH >= 0.2.2-rc.1）')
      }
      return Base
    })
    return basePromise
  }

  const ensureDefineTool = () => {
    defineToolPromise ??= ctx.loader.import('@deepseek-ai/dsh-tools', () => ({})).then((mod) => {
      if (typeof mod.defineTool !== 'function') throw new Error('无法加载 defineTool')
      return mod.defineTool
    })
    return defineToolPromise
  }

  const unmount = (agent) => {
    const record = records.get(agent)
    if (record === undefined) return
    records.delete(agent)
    for (const dispose of [...(record.disposers ?? [])].reverse()) {
      try {
        dispose()
      } catch (error) {
        ctx.logger.debug?.(`dsh-wsl-shift: 撤销注册失败（会话可能已销毁）：${String(error)}`)
      }
    }
  }

  const mount = async (agent) => {
    if (!runtime.ready || stopped) return
    // dsh-bash-env 在管终端时，我们只提供 createWslBashToolFor 能力，不注册 bash。
    if (bashEnvOwnsTerminal()) return
    const existing = records.get(agent)
    if (existing?.installed === true || existing?.busy === true) return
    const record = existing ?? {}
    record.busy = true
    records.set(agent, record)
    try {
      const [Base, defineTool] = await Promise.all([ensureBase(), ensureDefineTool()])
      const workingDirectory = ctx.get('workingDirectory')
      let cwd = process.cwd()
      if (workingDirectory !== undefined) {
        try {
          cwd = await workingDirectory.ensure(agent, undefined)
        } catch (error) {
          warn(`读取会话工作目录失败，回退到进程目录：${String(error)}`)
        }
      }
      let posixCwd
      try {
        posixCwd = windowsToPosix(cwd)
      } catch (error) {
        warn(`工作区不在 Windows 盘符上，跳过本会话：${String(error)}`)
        records.delete(agent)
        return
      }
      const isolated = agent.ctx.isolate('shell')
      const subprocess = ctx.get('subprocess')
      if (subprocess !== undefined) {
        Object.defineProperty(isolated, 'subprocess', { value: subprocess, configurable: true })
      }
      const tool = createWslBashTool({
        Base,
        defineTool,
        ctx: isolated,
        runtime,
        posixCwd,
        onWarning: warn,
      })
      const disposers = [agent.ctx.tools.register(tool)]
      if (runtime.config.hidePwsh !== false) {
        try {
          disposers.push(agent.ctx.tools.restrict({ deny: ['pwsh'] }))
        } catch (error) {
          ctx.logger.debug?.(`dsh-wsl-shift: 无需隐藏 pwsh：${String(error)}`)
        }
      }
      disposers.push(agent.ctx.systemPrompt.section({
        name: 'wsl-shift/toolchain',
        order: 1010,
        text: () => toolchainRule(runtime),
      }))
      record.disposers = disposers
      record.installed = true
      record.posixCwd = posixCwd
      ctx.logger.debug?.(`dsh-wsl-shift: 已为会话挂载 WSL bash 工具（${posixCwd}）`)
    } catch (error) {
      warn(`挂载 WSL bash 工具失败：${String(error)}`)
      unmount(agent)
    } finally {
      record.busy = false
    }
  }

  const reconcile = async () => {
    // 联动模式下不注册 bash：dsh-bash-env 负责终端路由，只在它选中 wsl 时
    // 通过 createWslBashToolFor 复用我们的执行器。
    if (bashEnvOwnsTerminal()) {
      for (const agent of [...records.keys()]) unmount(agent)
      return
    }
    for (const agent of ctx.agents.list()) {
      await mount(agent)
    }
  }

  // reconcile 可能被定时器、事件、ready 回调同时触发：串行化，避免同一会话
  // 被并行挂载/撤销（重复注册会抛 "tool bash is already registered"）。
  let reconcileChain = Promise.resolve()
  const scheduleReconcile = () => {
    reconcileChain = reconcileChain
      .then(() => reconcile())
      .catch((error) => warn(`对账失败：${String(error)}`))
    return reconcileChain
  }

  // 握手是动态的：dsh-bash-env 可能在我们之后才启用/停用。
  // tools/change 不一定会为对方的启停触发，所以这里再加一个轻量轮询。
  let lastLinked = bashEnvOwnsTerminal()
  reconcileHook = () => {
    pokeHandshake()
    void scheduleReconcile()
  }
  const pokeHandshake = () => {
    const linked = bashEnvOwnsTerminal()
    if (linked === lastLinked) return
    lastLinked = linked
    ctx.logger.info?.(
      linked
        ? 'dsh-wsl-shift: 检测到 dsh-bash-env 接管终端，撤回自己注册的 bash（改为提供执行器）'
        : 'dsh-wsl-shift: dsh-bash-env 不再接管终端，恢复独立模式的 bash 注册',
    )
    void scheduleReconcile()
  }

  // 每个 Agent 的工具注册都挂在它自己的 ctx 上，随 Agent 销毁。
  ctx.effect(() => {
    const disposers = [
      ctx.on('agent/created', ({ agent }) => {
        if (bashEnvOwnsTerminal()) return
        void mount(agent)
      }),
      ctx.on('agent/disposed', ({ agent }) => {
        unmount(agent)
      }),
      ctx.on('tools/change', () => {
        pokeHandshake()
        void scheduleReconcile()
      }),
    ]
    const timer = setInterval(pokeHandshake, 1500)
    if (typeof timer.unref === 'function') timer.unref()
    return () => {
      stopped = true
      clearInterval(timer)
      for (const dispose of disposers) dispose()
      for (const agent of [...records.keys()]) unmount(agent)
    }
  })

  // 兜底：模型凭上下文惯性调用 pwsh 时给出明确指引（不重写命令）。
  // 只在 hidePwsh 生效时才拦截；配置成保留 pwsh 的用户不应被挡。
  ctx.effect(() => ctx.tools.guard((exec) => {
    if (exec.name !== 'pwsh') return undefined
    if (runtime.config.hidePwsh === false) return undefined
    const agent = exec.agent ?? ctx.agents.currentInitiator()
    if (agent === undefined) return undefined
    if (records.get(agent)?.installed !== true) return undefined
    return '本会话的命令统一在 WSL 内执行，`pwsh` 已被隐藏。请改用 `bash` 工具；bash 里的路径用 `/mnt/<drive>/...`。'
  }))

  // 停插件时先停 Server，避免遗留进程。
  ctx.effect(() => () => {
    stopped = true
    if (activeRuntime === runtime) {
      activeRuntime = undefined
      activeCtx = undefined
      if (typeof globalThis !== 'undefined') delete globalThis.__DSH_WSL_SHIFT__
    }
    void runtime.stop()
  })

  const doctor = async () => {
    const linked = bashEnvOwnsTerminal()
    const installed = ctx.agents.list().filter((agent) => records.get(agent)?.installed === true).length
    return {
      ...(await runtime.doctor()),
      integration: {
        api: WSL_SHIFT_API,
        // linked：dsh-bash-env 在管终端，我们只在它选中 wsl 时提供执行器；
        // standalone：没有别人管终端，我们自己注册 bash。
        mode: linked ? 'linked' : 'standalone',
        handshakePublished: globalThis.__DSH_WSL_SHIFT__ !== undefined,
        bashEnvHandshake: globalThis.__DSH_BASH_ENV__ ?? null,
        bashEnvOwnsTerminal: linked,
        // 当前在多少个 Agent 上注册了我们自己的 bash（联动模式必须为 0）。
        registeredBashAgents: installed,
      },
      agents: ctx.agents.list().map((agent) => ({
        id: agent.id,
        installed: records.get(agent)?.installed === true,
        posixCwd: records.get(agent)?.posixCwd,
      })),
    }
  }

  ctx.inject(['commands'], (commandCtx) => {
    ctx.effect(() => commandCtx.commands.register({
      name: 'wsl-shift',
      description: '查看 / 诊断 WSL 工具链搬移插件',
      input: { hint: 'status | doctor | restart' },
      handler: async ({ rawInput }) => {
        const arg = String(rawInput ?? '').trim().toLowerCase()
        if (arg === 'restart') {
          await runtime.stop()
          runtime.ready = false
          try {
            await runtime.start()
            await reconcile()
            // 端口 / token 都换了：必须重新发布握手并唤醒 onReady 订阅者，
            // 否则 dsh-bash-env 会继续用旧 endpoint 的执行器（它的 ready 代数靠这个推进）。
            publishReady()
            return { kind: 'success', text: `已重启：${runtime.endpoint}（${runtime.distro}）` }
          } catch (error) {
            publishReady()
            return { kind: 'error', text: `重启失败：${String(error)}` }
          }
        }
        if (arg === 'status') {
          const linked = bashEnvOwnsTerminal()
          const installed = ctx.agents.list().filter((agent) => records.get(agent)?.installed === true).length
          return {
            kind: 'success',
            text: [
              `ready=${runtime.ready}`,
              `distro=${runtime.distro ?? '(未启动)'}`,
              `endpoint=${runtime.endpoint ?? '(未启动)'}`,
              `hook=${runtime.selfCheck?.active === true ? 'active' : 'unknown/inactive'}`,
              `mode=${linked ? 'linked（dsh-bash-env 管路由）' : 'standalone（自己注册 bash）'}`,
              `registeredBash=${installed} 个会话`,
            ].join('\n'),
          }
        }
        if (arg === 'doctor') {
          const report = await doctor()
          return { kind: 'success', text: JSON.stringify(report, null, 2) }
        }
        return { kind: 'error', text: '用法：/wsl-shift status | doctor | restart' }
      },
    }))
  })

  ctx.inject(['webServer'], (webCtx) => {
    ctx.effect(() => webCtx.webServer.register({
      path: '/plugins/dsh-wsl-shift/doctor',
      handler: (request, response) => {
        if (request.method !== 'GET') {
          response.statusCode = 405
          response.setHeader('allow', 'GET')
          response.end()
          return
        }
        void doctor()
          .then((report) => {
            const body = JSON.stringify(report, null, 2)
            response.statusCode = 200
            response.setHeader('content-type', 'application/json; charset=utf-8')
            response.end(body)
          })
          .catch((error) => {
            response.statusCode = 500
            response.setHeader('content-type', 'application/json; charset=utf-8')
            response.end(JSON.stringify({ ok: false, error: String(error) }))
          })
      },
    }))
  })

  void runtime
    .start()
    .then(() => {
      publishReady()
      return scheduleReconcile()
    })
    .catch((error) => {
      warn(`未启用：${String(error)}。会话会继续使用原生 pwsh。`)
      publishReady()
    })
}