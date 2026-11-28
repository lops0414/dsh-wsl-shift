import { isAbsolute, resolve as resolvePath } from 'node:path'

import { posixToWindows, shQuote, windowsToPosix } from './wsl.js'

/**
 * Agent 作用域的 bash 工具：命令在 WSL 内执行，环境里带 LD_PRELOAD 与插件配置。
 *
 * 复用官方 LocalBashExecutor 的进程机制（超时、输出截断、spill、终止、jobs 集成），
 * 只把 argv 换成 `wsl.exe -d <distro> -- /bin/bash -lc <script>`。
 */
const DEFAULT_TIMEOUT_MS = 120000
const MAX_TIMEOUT_MS = 600000
const BACKGROUND_TIMEOUT_MS = 24 * 60 * 60 * 1000
const MAX_OUTPUT_BYTES = 64000
const MAX_SPILL_BYTES = 64 * 1024 * 1024
const GRACE_MS = 3000

const field = (value) => ({ get: () => value })

function executorConfig(timeoutMs) {
  return {
    cwd: field(undefined),
    timeoutMs: field(timeoutMs),
    maxTimeoutMs: field(BACKGROUND_TIMEOUT_MS),
    maxOutputBytes: field(MAX_OUTPUT_BYTES),
    maxSpillBytes: field(MAX_SPILL_BYTES),
    graceMs: field(GRACE_MS),
  }
}

function streamText(output) {
  if (!output.truncated) return output.text
  return `${output.text}\n[output truncated; full output: ${output.spillPath ?? '(unavailable)'}]`
}

function renderResult(result) {
  const out = streamText(result.stdout)
  const err = streamText(result.stderr)
  let body = out
  if (err.length > 0) {
    if (body.length > 0 && !body.endsWith('\n')) body += '\n'
    body += `[stderr]\n${err}`
  }
  if (body.length === 0) body = '(no output)'

  const markers = []
  if (result.timedOut) markers.push(`[timed out after ${result.timeoutMs}ms]`)
  if (result.signal !== null) markers.push(`[killed by signal: ${result.signal}]`)
  else if (typeof result.exitCode === 'number' && result.exitCode !== 0) {
    markers.push(`[exit code: ${result.exitCode}]`)
  }
  if (markers.length === 0) return body
  if (!body.endsWith('\n')) body += '\n'
  return body + markers.join('\n')
}

function processSources(proc) {
  const source = (channel) => ({
    channel,
    read: (fromByte) => {
      const live = proc()
      return live === undefined
        ? { text: '', nextOffset: fromByte, lossy: false }
        : live.observed[channel].readFrom(fromByte)
    },
  })
  return [source('stdout'), source('stderr')]
}

function processOutcome(proc) {
  if (proc.status === 'killed') {
    return {
      status: 'killed',
      detail: proc.signal !== null ? `signal: ${proc.signal}` : 'killed before exit',
    }
  }
  return { status: 'completed', detail: `exit code: ${proc.exitCode ?? 0}` }
}

function processJob(start, outcome) {
  const controller = new AbortController()
  let proc
  return {
    cancel: (reason) => {
      if (controller.signal.aborted) return
      controller.abort(reason)
      proc?.kill?.()
    },
    done: (async () => {
      try {
        proc = await start(controller.signal)
        try {
          if (controller.signal.aborted) proc.kill?.()
        } finally {
          await proc.done
        }
        return outcome(proc)
      } catch (error) {
        return {
          status: controller.signal.aborted && proc === undefined ? 'killed' : 'failed',
          detail: error instanceof Error ? error.message : String(error),
        }
      }
    })(),
  }
}

/** 把（可能是 POSIX 的）workdir 归一化成 Windows 路径：spawn 的 cwd 必须是它。 */
function toWindowsWorkdir(workdir, fallback) {
  if (typeof workdir === 'string' && /^[A-Za-z]:[\\/]/.test(workdir)) return workdir
  if (typeof workdir === 'string' && workdir.startsWith('/mnt/')) return posixToWindows(workdir)
  return fallback
}

/**
 * 生成 bash 工具定义。
 *
 * @param {object} options
 * @param {Function} options.Base LocalBashExecutor
 * @param {Function} options.defineTool 官方 defineTool
 * @param {object} options.ctx Agent 作用域的隔离 Context
 * @param {import('./runtime.js').ShiftRuntime} options.runtime
 * @param {string} options.posixCwd 会话工作目录的 WSL 路径
 * @param {(msg: string) => void} [options.onWarning]
 */
export function createWslBashTool({ Base, defineTool, ctx, runtime, posixCwd, onWarning }) {
  class WslBashExecutor extends Base {
    async execute(spec) {
      // 进程的 cwd 必须是 Windows 路径（wsl.exe 由 Windows 启动）；
      // 真正的 Linux 工作目录靠脚本里的 cd 切换。
      let posix = posixCwd
      try {
        posix = windowsToPosix(spec.workdir)
      } catch {
        // workdir 不是盘符路径时沿用会话目录。
      }
      const script = `${runtime.preamble()}cd ${shQuote(posix)} || { echo "dsh-wsl-shift: 无法进入工作目录 ${posix}" >&2; exit 1; }\n${spec.command}`
      // 关键：脚本走 stdin，不要走 argv。
      // wsl.exe 会把多个 argv 拼成一条命令行交给 /init，中间还会再过一层 shell；
      // 实测这层会吃掉脚本里的双引号、提前展开 $VAR（GOCACHE 变空串、
      // `echo "a  b"` 被拆成两个词）。改用 `bash -ls` + stdin 后，脚本原样进入 bash。
      return this.executeArgv({ ...spec, stdin: script }, [
        runtime.wslExe,
        '-d',
        runtime.distro,
        '--',
        '/bin/bash',
        '-ls',
      ])
    }

    spawnSpec(spec, argv, stdoutMaxBytes, signal) {
      const spawnSpec = super.spawnSpec(spec, argv, stdoutMaxBytes, signal)
      return {
        ...spawnSpec,
        env: {
          ...spawnSpec.env,
          // wsl.exe 默认 UTF-16LE 输出，WSL_UTF8=1 让它输出 UTF-8。
          WSL_UTF8: '1',
        },
      }
    }
  }

  const executor = new WslBashExecutor(ctx, executorConfig(runtime.config.cacheTtlMs > 0 ? DEFAULT_TIMEOUT_MS : DEFAULT_TIMEOUT_MS))

  return defineTool({
    name: 'bash',
    description: [
      'Execute a bash command inside WSL (the Linux distribution), returning stdout/stderr.',
      'The working directory is mapped to /mnt/<drive>/..., and file metadata/IO for that mount is',
      'accelerated by a local Windows server instead of the slow 9P path.',
      'Each call runs in a fresh non-login shell; pass `workdir` instead of using `cd`.',
      'Set `run_in_background: true` to start a background job and return its job id.',
      'Use POSIX paths (/mnt/d/...) inside commands; the read/write/edit/glob/grep tools still take Windows paths.',
      'Provide `description` before `command` in the arguments.',
    ].join(' '),
    parameters: {
      description: {
        type: 'string',
        required: true,
        description: 'Clear, concise description of what this command does in active voice (5-10 words, shown in the UI).',
      },
      command: {
        type: 'string',
        required: true,
        description: 'The bash command to execute inside WSL.',
      },
      timeoutMs: {
        type: 'number',
        description: 'Timeout in milliseconds. Defaults to 120000; capped at 600000. Ignored for background jobs.',
      },
      workdir: {
        type: 'string',
        description: 'Working directory for this command. Defaults to the session workspace (mapped into WSL).',
      },
      run_in_background: {
        type: 'boolean',
        description: 'Run in the background and return a job id immediately (collect with job_output, stop with job_kill). No timeout applies.',
      },
    },
    output: {
      schema: { type: 'string' },
      render: (_args, value) => [{ type: 'text', text: value }],
    },
    async execute(args, exec) {
      const agent = exec.agent
      // spawn 的 cwd 必须是 Windows 路径；Linux 工作目录由 execute() 里的 cd 处理。
      let workdir = process.cwd()
      if (agent !== undefined) {
        try {
          const workingDirectory = ctx.get('workingDirectory')
          if (workingDirectory !== undefined) {
            workdir = await workingDirectory.ensure(agent, exec.signal)
          }
        } catch (error) {
          onWarning?.(`无法读取会话工作目录，回退到进程目录：${String(error)}`)
        }
      }
      if (typeof args.workdir === 'string' && args.workdir.length > 0) {
        const raw = args.workdir
        try {
          if (raw.startsWith('/mnt/') || (raw.startsWith('/') && isAbsolute(raw))) {
            workdir = posixToWindows(raw)
          } else if (/^[A-Za-z]:[\\/]/.test(raw)) {
            workdir = raw
          } else {
            workdir = resolvePath(workdir, raw)
          }
        } catch (error) {
          onWarning?.(`无法把 workdir 映射回 Windows，沿用会话目录：${String(error)}`)
        }
      }

      let dshEnv
      try {
        const shellEnv = ctx.get('shellEnv')
        if (shellEnv !== undefined && typeof shellEnv.collect === 'function') dshEnv = shellEnv.collect(exec)
      } catch (error) {
        onWarning?.(`无法收集 DSH_* 环境：${String(error)}`)
      }

      if (args.run_in_background === true) {
        const jobs = ctx.get('jobs')
        if (jobs === undefined) {
          throw new Error('background jobs are unavailable in this composition (ctx.jobs is missing)')
        }
        let proc
        const jobId = jobs.start({
          kind: 'bash',
          label: args.command,
          ...exec.callId === undefined
            ? {}
            : { toolCall: { callId: exec.callId, ...exec.rootCallId === undefined ? {} : { rootCallId: exec.rootCallId } } },
          ...agent === undefined ? {} : { owner: agent.id },
          output: processSources(() => proc),
          run: () => {
            const hooks = processJob(
              async (signal) => {
                const spec = executor.resolve({
                  command: args.command,
                  workdir,
                  timeoutMs: BACKGROUND_TIMEOUT_MS,
                  ...dshEnv === undefined ? {} : { dshEnv },
                  signal,
                })
                proc = await executor.execute(spec)
                return proc
              },
              processOutcome,
            )
            return { done: hooks.done, cancel: hooks.cancel }
          },
        })
        return `background job started: ${jobId}\n[status: running]`
      }

      const spec = executor.resolve({
        command: args.command,
        workdir,
        ...args.timeoutMs === undefined
          ? {}
          : { timeoutMs: Math.min(MAX_TIMEOUT_MS, Math.max(1, args.timeoutMs)) },
        ...dshEnv === undefined ? {} : { dshEnv },
        signal: exec.signal,
      })
      const handle = await executor.execute(spec)
      await handle.done
      return renderResult(await handle.result())
    },
  })
}