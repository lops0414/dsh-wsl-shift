import { createWslBashTool } from './lib/bash-tool.js'
import { ShiftRuntime } from './lib/runtime.js'
import { windowsToPosix } from './lib/wsl.js'
import { writeDefaultConfigIfMissing } from './lib/config.js'

export const name = 'dsh-wsl-shift'
export const inject = ['tools', 'agents', 'systemPrompt']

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
    for (const agent of ctx.agents.list()) {
      await mount(agent)
    }
  }

  // 每个 Agent 的工具注册都挂在它自己的 ctx 上，随 Agent 销毁。
  ctx.effect(() => {
    const disposers = [
      ctx.on('agent/created', ({ agent }) => {
        void mount(agent)
      }),
      ctx.on('agent/disposed', ({ agent }) => {
        unmount(agent)
      }),
      ctx.on('tools/change', () => {
        void reconcile()
      }),
    ]
    return () => {
      stopped = true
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
    void runtime.stop()
  })

  const doctor = async () => ({
    ...(await runtime.doctor()),
    agents: ctx.agents.list().map((agent) => ({
      id: agent.id,
      installed: records.get(agent)?.installed === true,
      posixCwd: records.get(agent)?.posixCwd,
    })),
  })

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
            return { kind: 'success', text: `已重启：${runtime.endpoint}（${runtime.distro}）` }
          } catch (error) {
            return { kind: 'error', text: `重启失败：${String(error)}` }
          }
        }
        if (arg === 'status') {
          return {
            kind: 'success',
            text: [
              `ready=${runtime.ready}`,
              `distro=${runtime.distro ?? '(未启动)'}`,
              `endpoint=${runtime.endpoint ?? '(未启动)'}`,
              `hook=${runtime.selfCheck?.active === true ? 'active' : 'unknown/inactive'}`,
              `agents=${records.size}`,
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
    .then(() => reconcile())
    .catch((error) => {
      warn(`未启用：${String(error)}。会话会继续使用原生 pwsh。`)
    })
}